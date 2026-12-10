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
		{"detail", "from 2001:db8::1 and fe80::1 and ::1 at 12:34:56", "from 2001:db8:x and fe80:0:x and 0:0:x at 12:34:56"},
		{"detail", "alice@x.com,bob@y.org;carol@localhost", "<email>,<email>;<email>"},
		{"detail", "select now()::date, x::int, abc::date, ab::cd, 1:2:3:4:5:6:7:8:9, :: done", "select now()::date, x::int, abc::date, ab:0:x, 1:2:3:4:5:6:7:8:9, :: done"},
		{"detail", "ipv6 is fe80::1", "ipv6 is fe80:0:x"},
		{"detail", json.RawMessage(`{"name":"Ann","Phone":"555","alice@x.com":true,"nested":{"user_id":"U1","city":"X"}}`),
			`{"\u003cemail\u003e":true,"Phone":"\u003cmasked\u003e","name":"\u003cmasked\u003e","nested":{"city":"\u003cmasked\u003e","user_id":"U1"}}`},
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
