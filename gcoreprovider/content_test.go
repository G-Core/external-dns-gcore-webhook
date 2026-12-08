package gcoreprovider

import (
	"encoding/json"
	"reflect"
	"testing"
)

func Test_contentFromValue(t *testing.T) {
	tests := []struct {
		rType, value string
		want         []any
	}{
		{"A", "1.2.3.4", []any{"1.2.3.4"}},
		{"TXT", "heritage=external-dns,external-dns/owner=default", []any{"heritage=external-dns,external-dns/owner=default"}},
		{"MX", "10 mail.test.com", []any{int64(10), "mail.test.com"}},
		{"SRV", "10 20 5060 sip.test.com", []any{int64(10), int64(20), int64(5060), "sip.test.com"}},
		{"CAA", "0 issue letsencrypt.org", []any{int64(0), "issue", "letsencrypt.org"}},
		{"HTTPS", `1 . alpn="h3,h2" port=443`, []any{uint16(1), ".", []any{"alpn", "h3", "h2"}, []any{"port", uint16(443)}}},
		{"SVCB", `1 svc.test.com. alpn="h2"`, []any{uint16(1), "svc.test.com.", []any{"alpn", "h2"}}},
	}
	for _, tt := range tests {
		if got := contentFromValue(tt.rType, tt.value); !reflect.DeepEqual(got, tt.want) {
			t.Errorf("contentFromValue(%q, %q) = %#v, want %#v", tt.rType, tt.value, got, tt.want)
		}
	}
}

// Test_contentFromValue_invalid checks that an MX, SRV or CAA value with a
// missing field, or a number that does not parse or does not fit, gives no
// content: such a value is skipped instead of written with a 0.
func Test_contentFromValue_invalid(t *testing.T) {
	tests := []struct {
		rType, value string
	}{
		{"MX", "mail.test.com"},
		{"MX", "abc mail.test.com"},
		{"MX", "-1 mail.test.com"},
		{"MX", "65536 mail.test.com"},
		{"SRV", "10 20 sip.test.com"},
		{"SRV", "x 20 5060 sip.test.com"},
		{"SRV", "10 x 5060 sip.test.com"},
		{"SRV", "10 20 x sip.test.com"},
		{"SRV", "10 20 65536 sip.test.com"},
		{"CAA", "0 issue"},
		{"CAA", "x issue letsencrypt.org"},
		{"CAA", "256 issue letsencrypt.org"},
	}
	for _, tt := range tests {
		if got := contentFromValue(tt.rType, tt.value); got != nil {
			t.Errorf("contentFromValue(%q, %q) = %#v, want nil", tt.rType, tt.value, got)
		}
	}
}

// Test_contentToString_fromJSON checks the delete-matching path: content read
// from an API response is decoded as float64 numbers and []any params.
func Test_contentToString_fromJSON(t *testing.T) {
	tests := []struct {
		rType, value string
	}{
		{"A", "1.2.3.4"},
		{"TXT", "heritage=external-dns,external-dns/owner=default"},
		{"MX", "10 mail.test.com"},
		{"SRV", "10 20 5060 sip.test.com"},
		{"CAA", "0 issue letsencrypt.org"},
		{"HTTPS", `1 . alpn="h3,h2" port=443`},
	}
	for _, tt := range tests {
		raw, err := json.Marshal(contentFromValue(tt.rType, tt.value))
		if err != nil {
			t.Fatal(err)
		}
		var decoded []any
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Fatal(err)
		}
		if got := contentToString(decoded); got != tt.value {
			t.Errorf("%s: contentToString(%s) = %q, want %q", tt.rType, raw, got, tt.value)
		}
	}
}
