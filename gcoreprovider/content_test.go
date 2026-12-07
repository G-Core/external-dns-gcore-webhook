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
