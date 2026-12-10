package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/netip"
	"regexp"
	"strings"
)

// PII masking for MCP query results, so agent transcripts never carry raw
// personal data. Columns whose name looks personal are replaced outright;
// other values have emails and IP addresses redacted. Safe ID-like columns
// only get email redaction.
var (
	piiColumn  = regexp.MustCompile(`(?i)(email|phone|ip|remote|address|addr|name|lat|long|city|street|zip)`)
	safeColumn = regexp.MustCompile(`(?i)^(user_?id|project_?id|tenant_?id|actor_?id|id|action|method|type|occurred|created|country|geo_country|count|n)$`)
	emailValue = regexp.MustCompile(`[^@\s,;<>()\[\]"']+@[^@\s,;<>()\[\]"']+`)
	ipv4Value  = regexp.MustCompile(`\b(\d{1,3})\.(\d{1,3})\.\d{1,3}\.\d{1,3}\b`)
	// IPv6 candidates (two or more colons) are confirmed with netip.ParseAddr,
	// so compressed forms like fe80::1 are caught and timestamps are not.
	ipv6Candidate = regexp.MustCompile(`(?i)[0-9a-f]{0,4}(?::[0-9a-f]{0,4}){2,7}`)
)

const maskedValue = "<masked>"

func maskPIIRows(columns []string, rows [][]any) [][]any {
	masked := make([][]any, len(rows))
	for i, row := range rows {
		masked[i] = make([]any, len(row))
		for j, value := range row {
			column := ""
			if j < len(columns) {
				column = columns[j]
			}
			masked[i][j] = maskPIIValue(column, value)
		}
	}
	return masked
}

func maskPIIValue(column string, value any) any {
	if value == nil {
		return nil
	}
	safe := safeColumn.MatchString(column)
	if !safe && piiColumn.MatchString(column) {
		return maskedValue
	}
	switch v := value.(type) {
	case string:
		return maskPIIText(v, safe)
	case json.RawMessage:
		// jsonb, arrays, inet and other pgtype values: mask the strings inside.
		decoder := json.NewDecoder(bytes.NewReader(v))
		decoder.UseNumber()
		var decoded any
		if err := decoder.Decode(&decoded); err != nil {
			return maskedValue
		}
		// Re-encoding values json just decoded cannot fail.
		encoded, _ := json.Marshal(maskPIIJSON(decoded, safe))
		return json.RawMessage(encoded)
	default:
		return value
	}
}

func maskPIIJSON(value any, safe bool) any {
	switch v := value.(type) {
	case string:
		return maskPIIText(v, safe)
	case map[string]any:
		// Keys get the same treatment as column names (row_to_json output),
		// and are masked themselves in case they hold an email or address.
		masked := make(map[string]any, len(v))
		for k, item := range v {
			if !safeColumn.MatchString(k) && piiColumn.MatchString(k) {
				masked[maskPIIText(k, safe)] = maskedValue
				continue
			}
			masked[maskPIIText(k, safe)] = maskPIIJSON(item, safe)
		}
		return masked
	case []any:
		for i, item := range v {
			v[i] = maskPIIJSON(item, safe)
		}
	}
	return value
}

func maskPIIText(text string, safe bool) string {
	text = emailValue.ReplaceAllString(text, "<email>")
	if safe {
		return text
	}
	text = ipv4Value.ReplaceAllString(text, "${1}.${2}.x.x")
	return maskIPv6(text)
}

// maskIPv6 replaces IPv6 addresses that stand alone as tokens, so casts such
// as now()::date or x::int are left untouched.
func maskIPv6(text string) string {
	var b strings.Builder
	last := 0
	for _, m := range ipv6Candidate.FindAllStringIndex(text, -1) {
		start, end := m[0], m[1]
		candidate := text[start:end]
		if start > 0 && isTokenByte(text[start-1]) || end < len(text) && isTokenByte(text[end]) ||
			!strings.ContainsAny(candidate, "0123456789abcdefABCDEF") {
			continue
		}
		addr, err := netip.ParseAddr(candidate)
		if err != nil {
			continue
		}
		a := addr.As16()
		b.WriteString(text[last:start])
		fmt.Fprintf(&b, "%x:%x:x", uint16(a[0])<<8|uint16(a[1]), uint16(a[2])<<8|uint16(a[3]))
		last = end
	}
	b.WriteString(text[last:])
	return b.String()
}

func isTokenByte(c byte) bool {
	return c == '_' || c == ':' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= 0x80
}
