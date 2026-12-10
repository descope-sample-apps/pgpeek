package server

import (
	"encoding/json"
	"testing"
)

func TestMaskPIIValue(t *testing.T) {
	cases := []struct {
		column string
		value  any
		want   any
	}{
		{"user_email", "a@b.com", "<masked>"},
		{"first_name", "Ann", "<masked>"},
		{"client_ip", "10.0.0.1", "<masked>"},
		{"user_id", "U123", "U123"},
		{"user_id", "a@b.com", "<email>"},
		{"country", "10.0.0.1", "10.0.0.1"},
		{"detail", "login from 192.168.10.20 and fe80:0:1:2::3", "login from 192.168.x.x and fe80:0:x"},
		{"detail", "contact x@y.io", "contact <email>"},
		{"count", int64(3), int64(3)},
		{"detail", nil, nil},
		{"detail", json.RawMessage(`{"to":["x@y.io"],"n":12345678901234567890}`), `{"n":12345678901234567890,"to":["\u003cemail\u003e"]}`},
		{"detail", json.RawMessage(`"10.1.2.3/32"`), `"10.1.x.x/32"`},
		{"detail", json.RawMessage(`{bad`), "<masked>"},
	}
	for _, tc := range cases {
		got := maskPIIValue(tc.column, tc.value)
		if raw, ok := got.(json.RawMessage); ok {
			got = string(raw)
		}
		if got != tc.want {
			t.Errorf("maskPIIValue(%q, %v) = %v, want %v", tc.column, tc.value, got, tc.want)
		}
	}
}
