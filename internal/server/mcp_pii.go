package server

import (
	"bytes"
	"encoding/json"
	"regexp"
)

// PII masking for MCP query results, so agent transcripts never carry raw
// personal data. Columns whose name looks personal are replaced outright;
// other values have emails and IP addresses redacted. Safe ID-like columns
// only get email redaction.
var (
	piiColumn  = regexp.MustCompile(`(?i)(email|phone|ip|remote|address|addr|name|lat|long|city|street|zip)`)
	safeColumn = regexp.MustCompile(`(?i)^(user_?id|project_?id|tenant_?id|actor_?id|id|action|method|type|occurred|created|country|geo_country|count|n)$`)
	emailValue = regexp.MustCompile(`[^@\s]+@[^@\s]+\.[^@\s]+`)
	ipv4Value  = regexp.MustCompile(`\b(\d{1,3})\.(\d{1,3})\.\d{1,3}\.\d{1,3}\b`)
	ipv6Value  = regexp.MustCompile(`(?i)\b([0-9a-f]{1,4}:[0-9a-f]{1,4}):[0-9a-f:]{3,}\b`)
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
		for k, item := range v {
			v[k] = maskPIIJSON(item, safe)
		}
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
	return ipv6Value.ReplaceAllString(text, "${1}:x")
}
