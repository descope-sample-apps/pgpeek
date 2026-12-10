package guard

import (
	"errors"
	"strings"
	"testing"
)

func TestValidate_Allows(t *testing.T) {
	ok := []string{
		"SELECT 1",
		"select * from users where id = 1",
		"  SELECT now();  ",
		"WITH t AS (SELECT 1) SELECT * FROM t",
		"(SELECT 1) UNION (SELECT 2)",
		"SELECT update_time, created_at FROM events", // 'update' inside identifier
		"SELECT 'drop table users' AS note",          // keyword inside string literal
		"SELECT * FROM updates",                      // 'updates' not whole-word 'update'
		"SELECT * FROM t -- delete this later\n",     // keyword in comment
		"VALUES (1),(2)",
		"TABLE users",
		"EXPLAIN SELECT * FROM users",
		"SELECT col FROM t WHERE name = 'a;b'", // semicolon inside string
	}
	for _, q := range ok {
		if err := Validate(q); err != nil {
			t.Errorf("expected OK, got error for %q: %v", q, err)
		}
	}
}

func TestValidate_Rejects(t *testing.T) {
	bad := []string{
		"",
		"   ",
		"INSERT INTO users VALUES (1)",
		"UPDATE users SET x = 1",
		"DELETE FROM users",
		"DROP TABLE users",
		"TRUNCATE users",
		"SELECT 1; DROP TABLE users", // two statements
		"SELECT 1; SELECT 2",         // two statements
		`SELECT 1; "second"`,
		`SELECT foo$bar$; DROP TABLE users`,
		`SELECT ü$tag$; DROP TABLE users`,
		`SELECT E'foo\' '; DROP TABLE users`,
		"WITH t AS (SELECT 1) DELETE FROM t", // CTE then DML
		"SET statement_timeout = 0",          // session tampering
		"COPY users TO '/tmp/x'",             // exfil
		"CREATE TABLE x (id int)",            // DDL
		"GRANT ALL ON users TO public",       // privilege
		"SHOW server_version",                // SHOW no longer allowed
		"SHOW hba_file",                      // host-topology leak
		"SELECT * FROM pg_shadow",            // credential catalog
		"TABLE pg_authid",                    // credential catalog
		"SELECT * FROM pg_hba_file_rules",    // host topology
		"select 1; ",                         // wait: trailing semicolon should be OK
	}
	// The last entry is intentionally OK; verify trailing-semicolon handling separately.
	for _, q := range bad[:len(bad)-1] {
		if err := Validate(q); err == nil {
			t.Errorf("expected error, got OK for %q", q)
		}
	}
}

// EXPLAIN ANALYZE runs the statement it explains, so it is read-only exactly
// when its target is — and a SELECT target is.
func TestValidate_ExplainAnalyze(t *testing.T) {
	ok := []string{
		"EXPLAIN ANALYZE SELECT * FROM public.audit_events",
		"explain analyze verbose select count(*) from public.users",
		"EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) SELECT 1",
		"EXPLAIN (ANALYZE true) WITH t AS (SELECT 1) SELECT * FROM t",
		"EXPLAIN ANALYZE (SELECT 1) UNION (SELECT 2)",
		"EXPLAIN ANALYZE TABLE public.users",
	}
	for _, q := range ok {
		if err := Validate(q); err != nil {
			t.Errorf("expected OK, got error for %q: %v", q, err)
		}
	}

	bad := []string{
		"EXPLAIN ANALYZE DELETE FROM users",
		"EXPLAIN (ANALYZE) INSERT INTO users VALUES (1)",
		"EXPLAIN ANALYZE",                         // nothing to explain
		"EXPLAIN (ANALYZE SELECT * FROM users",    // unclosed option list
		"EXPLAIN ANALYZE SELECT * FROM pg_authid", // restricted catalog
		"ANALYZE users",                           // standalone ANALYZE still writes stats
	}
	for _, q := range bad {
		if err := Validate(q); err == nil {
			t.Errorf("expected error, got OK for %q", q)
		}
	}
}

func TestValidate_TrailingSemicolon(t *testing.T) {
	for _, q := range []string{"SELECT 1;", "SELECT 1; ", "SELECT 1;\n\n"} {
		if err := Validate(q); err != nil {
			t.Errorf("trailing semicolon should be allowed for %q: %v", q, err)
		}
	}
}

func TestPrepareCount(t *testing.T) {
	tests := map[string]string{
		"SELECT 1":                         "SELECT 1",
		"SELECT 1;":                        "SELECT 1",
		"SELECT ';' AS value; -- trailing": "SELECT ';' AS value",
		"VALUES (1); /* trailing */":       "VALUES (1)",
	}
	for query, want := range tests {
		got, err := PrepareCount(query)
		if err != nil {
			t.Fatalf("PrepareCount(%q): %v", query, err)
		}
		if got != want {
			t.Fatalf("PrepareCount(%q) = %q, want %q", query, got, want)
		}
	}
	if _, err := PrepareCount("EXPLAIN SELECT 1"); !errors.Is(err, ErrCountExplain) {
		t.Fatalf("EXPLAIN error = %v, want ErrCountExplain", err)
	}
	if _, err := PrepareCount("DELETE FROM users"); err == nil {
		t.Fatal("expected guard error")
	}
}

func TestDollarTagBoundaries(t *testing.T) {
	tests := []struct {
		sql  string
		at   int
		tag  string
		okay bool
	}{
		{sql: "foo$bar$", at: 3},
		{sql: "$", at: 0},
		{sql: "$$", at: 0, tag: "$$", okay: true},
		{sql: "$1$", at: 0},
		{sql: "$_tag$", at: 0, tag: "$_tag$", okay: true},
		{sql: "$bad-tag$", at: 0},
	}
	for _, test := range tests {
		tag, okay := dollarTag(test.sql, test.at)
		if tag != test.tag || okay != test.okay {
			t.Fatalf("dollarTag(%q, %d) = %q, %v", test.sql, test.at, tag, okay)
		}
	}
}

func TestValidate_RejectsRestrictedCatalogQuotedIdentifiers(t *testing.T) {
	queries := []string{
		`SELECT * FROM "pg_shadow"`,
		`SELECT * FROM pg_catalog."pg_authid"`,
		`SELECT * FROM "pg_hba_file_rules"`,
	}
	for _, q := range queries {
		if err := Validate(q); err == nil {
			t.Errorf("expected restricted catalog error for %q", q)
		}
	}
}

func TestValidate_AllowsRestrictedCatalogNamesInStringsAndComments(t *testing.T) {
	queries := []string{
		`SELECT 'pg_shadow' AS note`,
		"SELECT 1 -- pg_authid\n",
		`SELECT 1 AS "not "" a catalog"`,
	}
	for _, q := range queries {
		if err := Validate(q); err != nil {
			t.Errorf("expected OK for %q: %v", q, err)
		}
	}
}

func TestIsRestrictedRelation(t *testing.T) {
	if !IsRestrictedRelation("pg_shadow") || !IsRestrictedRelation("PG_AUTHID") {
		t.Fatal("expected sensitive catalogs to be restricted")
	}
	if IsRestrictedRelation("users") {
		t.Fatal("ordinary table should not be restricted")
	}
}

// FuzzValidate asserts the guard never panics on arbitrary input, and that any
// input it *accepts* really is a single statement beginning with an allowed
// keyword and containing no forbidden keyword (in masked form). This is the
// invariant the rest of the system relies on.
func FuzzValidate(f *testing.F) {
	seeds := []string{
		"", "SELECT 1", "select * from t; drop table t",
		"WITH x AS (SELECT 1) SELECT * FROM x",
		"-- c\nSELECT 1", "/* */ DELETE FROM t",
		"SELECT '$$'; $$", "$$a$$", "((((", "';--", "SET x=1",
	}
	for _, s := range seeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, sql string) {
		err := Validate(sql) // must never panic
		if err != nil {
			return
		}
		masked, statements := mask(sql)
		if statements > 1 {
			t.Errorf("accepted multi-statement input: %q", sql)
		}
		fk, after := firstKeyword(strings.TrimSpace(masked))
		if !allowedStart[fk] {
			t.Errorf("accepted input with disallowed leading keyword %q: %q", fk, sql)
		}
		body := strings.TrimSpace(masked)
		if fk == "EXPLAIN" {
			// EXPLAIN options are excluded from the keyword scan by design; the
			// explained statement still has to be clean.
			target, err := explainTarget(body[after:])
			if err != nil {
				t.Errorf("accepted EXPLAIN with unusable target: %q (%v)", sql, err)
				return
			}
			body = target
		}
		up := strings.ToUpper(body)
		for _, kw := range forbidden {
			if containsWord(up, kw) {
				t.Errorf("accepted input containing forbidden keyword %q: %q", kw, sql)
			}
		}
		relUp := strings.ToUpper(relationMask(sql))
		for _, rel := range forbiddenRelations {
			if containsWord(relUp, rel) {
				t.Errorf("accepted input referencing restricted catalog %q: %q", rel, sql)
			}
		}
	})
}

func TestValidate_DollarQuoted(t *testing.T) {
	// A dollar-quoted string containing a semicolon and a keyword must not trip
	// the multi-statement or keyword checks.
	q := "SELECT $$ delete; from $$ AS x"
	if err := Validate(q); err != nil {
		t.Errorf("dollar-quoted content should be ignored: %v", err)
	}
}

// TestMaskEdgeCases exercises every branch of the comment/string scanner.
func TestMaskEdgeCases(t *testing.T) {
	cases := []struct {
		name           string
		in             string
		wantStatements int
	}{
		{"nested block comment", "/* a /* b */ c */ SELECT 1", 1},
		{"unterminated block comment", "SELECT 1 /* unterminated", 1},
		{"unterminated single quote", "SELECT 'abc", 1},
		{"escaped single quote", "SELECT 'a''b'", 1},
		{"double-quoted ident", `SELECT "col" FROM t`, 1},
		{"escaped double quote", `SELECT "a""b" FROM t`, 1},
		{"unterminated double quote", `SELECT "abc`, 1},
		{"unterminated dollar quote", "SELECT $$ abc", 1},
		{"dollar tag with word", "SELECT $tag$ x $tag$ AS y", 1},
		{"line comment to EOF", "SELECT 1 -- trailing", 1},
		{"dollar then space (not a tag)", "SELECT 1 $ 2", 1},
		{"two statements", "SELECT 1; SELECT 2", 2},
		{"trailing semicolon only", "SELECT 1;", 1},
		{"three statements", "SELECT 1; SELECT 2; SELECT 3", 3},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, statements := mask(c.in)
			if statements != c.wantStatements {
				t.Errorf("mask(%q) statements = %d, want %d", c.in, statements, c.wantStatements)
			}
		})
	}
}

func TestDollarTag(t *testing.T) {
	cases := []struct {
		in      string
		wantTag string
		wantOK  bool
	}{
		{"$$", "$$", true},
		{"$tag$", "$tag$", true},
		{"$ ", "", false},   // space is not a word char
		{"$abc", "", false}, // no closing $
	}
	for _, c := range cases {
		tag, ok := dollarTag(c.in, 0)
		if tag != c.wantTag || ok != c.wantOK {
			t.Errorf("dollarTag(%q) = (%q, %v), want (%q, %v)", c.in, tag, ok, c.wantTag, c.wantOK)
		}
	}
}

func TestFirstKeywordEmpty(t *testing.T) {
	if got, _ := firstKeyword("((("); got != "" {
		t.Errorf("firstKeyword of only-parens = %q, want empty", got)
	}
}

func TestMaskLiterals(t *testing.T) {
	cases := map[string]string{
		"select * from users where email = 'a@b.com' and id = 42":    "select * from users where email = '' and id = 0",
		"SELECT x1, $1, 3.14e-2, .5 FROM t2 -- secret 'c'\nLIMIT 10": "SELECT x1, $1, 0, 0 FROM t2 LIMIT 0",
		`select E'it\'s', $$body$$, "Col 1" from "T"`:                `select E'', , Col 0 from T`,
		"1$$secret$$":                       "0",
		"select 1.5$tag$secret$tag$, a1$$x": "select 0 , a1$$x",
		"select $1$$x":                      "select $1$$x",
	}
	for in, want := range cases {
		if got := MaskLiterals(in); got != want {
			t.Errorf("MaskLiterals(%q) = %q, want %q", in, got, want)
		}
	}
}
