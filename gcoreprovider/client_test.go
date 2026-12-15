package gcoreprovider

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"

	"sigs.k8s.io/external-dns/endpoint"
	"sigs.k8s.io/external-dns/plan"
)

const testAPIKey = "test-key"

var userAgentRe = regexp.MustCompile(`^external-dns-gcore-webhook/v1\.2\.3 Gcore/Go \d+\.\d+\.\d+$`)

type fakeRequest struct {
	Method string
	Path   string
	Body   map[string]any
}

// fakeAPI is an in-memory Gcore DNS API. It answers like the live API: JSON on
// success, an "error" object without content type on 404/409, and a PUT that
// stores exactly what was sent (omitted meta/pickers are cleared).
type fakeAPI struct {
	t      *testing.T
	mu     sync.Mutex
	zones  []string
	rrsets map[string]map[string]any // key: zone/name/TYPE
	reqs   []fakeRequest
	// override, when set, may answer a request with the returned status (0 = no override).
	override func(r *http.Request) int
}

func newFakeAPI(t *testing.T, zones ...string) *fakeAPI {
	return &fakeAPI{t: t, zones: zones, rrsets: map[string]map[string]any{}}
}

func (f *fakeAPI) setRRSet(zone, name, recordType, rrsetJSON string) {
	var rrset map[string]any
	if err := json.Unmarshal([]byte(rrsetJSON), &rrset); err != nil {
		f.t.Fatalf("bad rrset json: %v", err)
	}
	f.rrsets[zone+"/"+name+"/"+recordType] = rrset
}

func (f *fakeAPI) writes() []fakeRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []fakeRequest
	for _, r := range f.reqs {
		if r.Method != http.MethodGet {
			out = append(out, r)
		}
	}
	return out
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if got := r.Header.Get("Authorization"); got != "APIKey "+testAPIKey {
		f.t.Errorf("%s %s: Authorization = %q", r.Method, r.URL.Path, got)
	}
	if ua := r.Header.Get("User-Agent"); !userAgentRe.MatchString(ua) {
		f.t.Errorf("%s %s: User-Agent = %q", r.Method, r.URL.Path, ua)
	}
	req := fakeRequest{Method: r.Method, Path: r.URL.Path}
	if b, _ := io.ReadAll(r.Body); len(b) > 0 {
		if err := json.Unmarshal(b, &req.Body); err != nil {
			f.t.Errorf("%s %s: body is not JSON: %s", r.Method, r.URL.Path, b)
		}
	}
	f.reqs = append(f.reqs, req)

	if f.override != nil {
		if status := f.override(r); status != 0 {
			writeError(w, status, "injected")
			return
		}
	}

	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/dns/v2/zones"), "/")
	switch {
	case len(parts) == 1 && r.Method == http.MethodGet: // list zones
		zones := make([]map[string]any, 0, len(f.zones))
		for _, z := range f.zones {
			zones = append(zones, map[string]any{"name": z})
		}
		writeJSON(w, map[string]any{"zones": zones, "total_amount": len(zones)})
	case len(parts) == 2 && r.Method == http.MethodGet: // zone details
		records := []map[string]any{}
		for key, rrset := range f.rrsets {
			k := strings.Split(key, "/")
			if k[0] != parts[1] {
				continue
			}
			var answers []string
			for _, rr := range rrset["resource_records"].([]any) {
				answers = append(answers, contentToString(rr.(map[string]any)["content"].([]any)))
			}
			records = append(records, map[string]any{
				"name": k[1], "type": k[2], "ttl": rrset["ttl"], "short_answers": answers,
			})
		}
		writeJSON(w, map[string]any{"name": parts[1], "records": records})
	case len(parts) == 4: // rrset
		key := parts[1] + "/" + parts[2] + "/" + parts[3]
		rrset, exists := f.rrsets[key]
		switch r.Method {
		case http.MethodGet:
			if !exists {
				writeError(w, http.StatusNotFound, "record is not found")
				return
			}
			writeJSON(w, rrset)
		case http.MethodPost:
			if exists {
				writeError(w, http.StatusConflict, "rrset is already exists")
				return
			}
			if hasDuplicateContent(req.Body) {
				writeError(w, http.StatusBadRequest, "two or more records have same content")
				return
			}
			f.rrsets[key] = req.Body
			writeJSON(w, req.Body)
		case http.MethodPut:
			if hasDuplicateContent(req.Body) {
				writeError(w, http.StatusBadRequest, "two or more records have same content")
				return
			}
			f.rrsets[key] = req.Body
			writeJSON(w, req.Body)
		case http.MethodDelete:
			if !exists {
				writeError(w, http.StatusNotFound, "record is not found")
				return
			}
			delete(f.rrsets, key)
			writeJSON(w, map[string]any{})
		}
	default:
		f.t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		writeError(w, http.StatusBadRequest, "unexpected")
	}
}

// hasDuplicateContent reports whether two records of an RRset body have the
// same content; the live API rejects such a write with 400.
func hasDuplicateContent(body map[string]any) bool {
	records, _ := body["resource_records"].([]any)
	seen := map[string]bool{}
	for _, r := range records {
		rec, _ := r.(map[string]any)
		content, _ := json.Marshal(rec["content"])
		if seen[string(content)] {
			return true
		}
		seen[string(content)] = true
	}
	return false
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	w.WriteHeader(status)
	_, _ = io.WriteString(w, `{"error":"`+msg+`"}`)
}

// newTestProvider builds the provider through NewProvider, pointing the legacy
// form of GCORE_API_URL (with "/dns") at the fake API.
func newTestProvider(t *testing.T, api *fakeAPI) *DnsProvider {
	t.Helper()
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	p, err := NewProvider(endpoint.DomainFilter{}, srv.URL+"/dns", testAPIKey, "v1.2.3", false)
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	return p
}

func requestLine(r fakeRequest) string { return r.Method + " " + r.Path }

// TestProvider_ApplyChanges_updateSingleTarget replaces the only target of an
// RRset with GeoDNS settings. The RRset must be updated with one PUT, not
// deleted and recreated, so its meta and pickers are kept.
func TestProvider_ApplyChanges_updateSingleTarget(t *testing.T) {
	api := newFakeAPI(t, "test.com")
	api.setRRSet("test.com", "my.test.com", "A", `{
		"ttl": 10,
		"meta": {"notes": "manual"},
		"pickers": [{"type": "geodns", "strict": true}, {"type": "first_n", "limit": 1}],
		"resource_records": [{"content": ["1.1.1.1"], "enabled": true}]}`)
	p := newTestProvider(t, api)

	err := p.ApplyChanges(context.Background(), &plan.Changes{
		UpdateOld: []*endpoint.Endpoint{endpoint.NewEndpointWithTTL("my.test.com", "A", 10, "1.1.1.1")},
		UpdateNew: []*endpoint.Endpoint{endpoint.NewEndpointWithTTL("my.test.com", "A", 10, "1.2.3.4")},
	})
	if err != nil {
		t.Fatalf("ApplyChanges: %v", err)
	}

	var got []string
	for _, r := range api.reqs {
		got = append(got, requestLine(r))
	}
	want := []string{
		"GET /dns/v2/zones",
		"GET /dns/v2/zones/test.com/my.test.com/A",
		"PUT /dns/v2/zones/test.com/my.test.com/A",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("requests:\n got  %q\n want %q", got, want)
	}
	wantBody := map[string]any{
		"ttl":  float64(10),
		"meta": map[string]any{"notes": "manual"},
		"pickers": []any{
			map[string]any{"type": "geodns", "strict": true},
			map[string]any{"type": "first_n", "limit": float64(1)},
		},
		"resource_records": []any{map[string]any{"content": []any{"1.2.3.4"}, "enabled": true}},
	}
	if body := api.reqs[2].Body; !reflect.DeepEqual(body, wantBody) {
		t.Errorf("PUT body:\n got  %v\n want %v", body, wantBody)
	}
}

// TestGcoreClient_UpdateRRSet covers the write UpdateRRSet sends for each
// outcome of removing and adding values.
func TestGcoreClient_UpdateRRSet(t *testing.T) {
	const rrset = `{"ttl": 120, "meta": {"notes": "manual"}, "pickers": [{"type": "first_n", "limit": 1}],
		"resource_records": [
			{"content": ["1.1.1.1"], "enabled": true},
			{"content": ["1.1.1.2"], "enabled": false, "meta": {"weight": 5}}]}`
	tests := []struct {
		name       string
		existing   string // rrset JSON; empty means no rrset
		remove     []string
		add        []string
		ttl        int
		wantWrites []string
		wantBody   map[string]any // body of the write, when not nil
	}{
		{
			name:       "partial replacement keeps the rest, meta and pickers",
			existing:   rrset,
			remove:     []string{"1.1.1.1"},
			add:        []string{"1.1.1.3"},
			ttl:        60,
			wantWrites: []string{"PUT /dns/v2/zones/test.com/my.test.com/A"},
			wantBody: map[string]any{
				"ttl":     float64(60),
				"meta":    map[string]any{"notes": "manual"},
				"pickers": []any{map[string]any{"type": "first_n", "limit": float64(1)}},
				"resource_records": []any{
					map[string]any{"content": []any{"1.1.1.3"}, "enabled": true},
					map[string]any{"content": []any{"1.1.1.2"}, "enabled": false, "meta": map[string]any{"weight": float64(5)}},
				},
			},
		},
		{
			name:       "removal only keeps the rrset ttl",
			existing:   rrset,
			remove:     []string{"1.1.1.1"},
			ttl:        0,
			wantWrites: []string{"PUT /dns/v2/zones/test.com/my.test.com/A"},
			wantBody: map[string]any{
				"ttl":     float64(120),
				"meta":    map[string]any{"notes": "manual"},
				"pickers": []any{map[string]any{"type": "first_n", "limit": float64(1)}},
				"resource_records": []any{
					map[string]any{"content": []any{"1.1.1.2"}, "enabled": false, "meta": map[string]any{"weight": float64(5)}},
				},
			},
		},
		{
			name:       "removing every value deletes the rrset",
			existing:   rrset,
			remove:     []string{"1.1.1.1", "1.1.1.2"},
			wantWrites: []string{"DELETE /dns/v2/zones/test.com/my.test.com/A"},
		},
		{
			name:       "missing rrset is created",
			add:        []string{"1.1.1.3"},
			ttl:        60,
			wantWrites: []string{"POST /dns/v2/zones/test.com/my.test.com/A"},
			wantBody: map[string]any{
				"ttl":              float64(60),
				"resource_records": []any{map[string]any{"content": []any{"1.1.1.3"}, "enabled": true}},
			},
		},
		{
			name:   "missing rrset with nothing to add is left alone",
			remove: []string{"1.1.1.1"},
		},
		{
			name:     "empty rrset with nothing to change is left alone",
			existing: `{"ttl": 120, "resource_records": []}`,
			remove:   []string{"1.1.1.1"},
		},
		{
			name:       "ttl only change is applied",
			existing:   rrset,
			ttl:        300,
			wantWrites: []string{"PUT /dns/v2/zones/test.com/my.test.com/A"},
			wantBody: map[string]any{
				"ttl":     float64(300),
				"meta":    map[string]any{"notes": "manual"},
				"pickers": []any{map[string]any{"type": "first_n", "limit": float64(1)}},
				"resource_records": []any{
					map[string]any{"content": []any{"1.1.1.1"}, "enabled": true},
					map[string]any{"content": []any{"1.1.1.2"}, "enabled": false, "meta": map[string]any{"weight": float64(5)}},
				},
			},
		},
		{
			name:     "same ttl and nothing else: no write",
			existing: rrset,
			ttl:      120,
		},
		{
			name:       "ttl 0 keeps the rrset ttl when adding",
			existing:   `{"ttl": 120, "resource_records": [{"content": ["1.1.1.1"], "enabled": true}]}`,
			add:        []string{"1.1.1.3"},
			wantWrites: []string{"PUT /dns/v2/zones/test.com/my.test.com/A"},
			wantBody: map[string]any{
				"ttl": float64(120),
				"resource_records": []any{
					map[string]any{"content": []any{"1.1.1.3"}, "enabled": true},
					map[string]any{"content": []any{"1.1.1.1"}, "enabled": true},
				},
			},
		},
		{
			name:     "removing a value the rrset does not have: no write",
			existing: rrset,
			remove:   []string{"9.9.9.9"},
		},
		{
			name:       "a value repeated in add is added once",
			add:        []string{"1.1.1.3", "1.1.1.3"},
			existing:   `{"ttl": 60, "resource_records": [{"content": ["1.1.1.1"], "enabled": true}]}`,
			ttl:        60,
			wantWrites: []string{"PUT /dns/v2/zones/test.com/my.test.com/A"},
			wantBody: map[string]any{
				"ttl": float64(60),
				"resource_records": []any{
					map[string]any{"content": []any{"1.1.1.3"}, "enabled": true},
					map[string]any{"content": []any{"1.1.1.1"}, "enabled": true},
				},
			},
		},
		{
			name:     "values already in place: no write",
			existing: rrset,
			remove:   []string{"9.9.9.9"},
			add:      []string{"1.1.1.1"},
			ttl:      120,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			api := newFakeAPI(t, "test.com")
			if tt.existing != "" {
				api.setRRSet("test.com", "my.test.com", "A", tt.existing)
			}
			p := newTestProvider(t, api)

			if err := p.client.UpdateRRSet(context.Background(), "test.com", "my.test.com", "A", tt.remove, tt.add, tt.ttl); err != nil {
				t.Fatalf("UpdateRRSet: %v", err)
			}
			var got []string
			for _, w := range api.writes() {
				got = append(got, requestLine(w))
			}
			if !reflect.DeepEqual(got, tt.wantWrites) {
				t.Fatalf("writes = %q, want %q", got, tt.wantWrites)
			}
			if tt.wantBody != nil {
				if body := api.writes()[0].Body; !reflect.DeepEqual(body, tt.wantBody) {
					t.Errorf("body:\n got  %v\n want %v", body, tt.wantBody)
				}
			}
		})
	}
}

func TestGcoreClient_UpdateRRSet_addKeepsExisting(t *testing.T) {
	api := newFakeAPI(t, "test.com")
	api.setRRSet("test.com", "my.test.com", "A", `{
		"ttl": 300,
		"meta": {"notes": "manual"},
		"pickers": [{"type": "geodns", "strict": true}, {"type": "first_n", "limit": 1}],
		"resource_records": [
			{"content": ["1.1.1.1"], "enabled": true},
			{"content": ["1.1.1.2"], "enabled": false, "meta": {"countries": ["DE"]}}
		]}`)
	p := newTestProvider(t, api)

	err := p.client.UpdateRRSet(context.Background(), "test.com", "my.test.com.", "A", nil, []string{"1.1.1.3"}, 60)
	if err != nil {
		t.Fatalf("UpdateRRSet: %v", err)
	}

	writes := api.writes()
	if len(writes) != 1 || requestLine(writes[0]) != "PUT /dns/v2/zones/test.com/my.test.com/A" {
		t.Fatalf("writes = %+v, want one PUT", writes)
	}
	want := map[string]any{
		"ttl":  float64(60),
		"meta": map[string]any{"notes": "manual"},
		"pickers": []any{
			map[string]any{"type": "geodns", "strict": true},
			map[string]any{"type": "first_n", "limit": float64(1)},
		},
		"resource_records": []any{
			map[string]any{"content": []any{"1.1.1.3"}, "enabled": true},
			map[string]any{"content": []any{"1.1.1.1"}, "enabled": true},
			map[string]any{"content": []any{"1.1.1.2"}, "enabled": false, "meta": map[string]any{"countries": []any{"DE"}}},
		},
	}
	if !reflect.DeepEqual(writes[0].Body, want) {
		t.Errorf("PUT body:\n got  %v\n want %v", writes[0].Body, want)
	}
}

func TestGcoreClient_UpdateRRSet_removeSRV(t *testing.T) {
	const srv1, srv2 = `[10, 20, 5060, "sip1.test.com."]`, `[10, 20, 5060, "sip2.test.com."]`
	tests := []struct {
		name       string
		existing   string // rrset JSON; empty means no rrset
		contents   []string
		wantWrites []string
		wantBody   map[string]any // body of the last write, when not nil
	}{
		{
			name: "partial SRV delete keeps the rest and the pickers",
			existing: `{"ttl": 120, "pickers": [{"type": "first_n", "limit": 1}], "resource_records": [
				{"content": ` + srv1 + `, "enabled": true},
				{"content": ` + srv2 + `, "enabled": false}]}`,
			contents:   []string{"10 20 5060 sip1.test.com."},
			wantWrites: []string{"PUT /dns/v2/zones/test.com/_sip._udp.test.com/SRV"},
			wantBody: map[string]any{
				"ttl":     float64(120),
				"pickers": []any{map[string]any{"type": "first_n", "limit": float64(1)}},
				"resource_records": []any{
					map[string]any{"content": []any{float64(10), float64(20), float64(5060), "sip2.test.com."}, "enabled": false},
				},
			},
		},
		{
			name:       "last record deletes the rrset",
			existing:   `{"ttl": 120, "resource_records": [{"content": ` + srv1 + `, "enabled": true}]}`,
			contents:   []string{"10 20 5060 sip1.test.com."},
			wantWrites: []string{"DELETE /dns/v2/zones/test.com/_sip._udp.test.com/SRV"},
		},
		{
			name:     "missing rrset is not an error",
			contents: []string{"10 20 5060 sip1.test.com."},
		},
		{
			name:     "empty rrset is left alone",
			existing: `{"ttl": 120, "resource_records": []}`,
			contents: []string{"10 20 5060 sip1.test.com."},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			api := newFakeAPI(t, "test.com")
			if tt.existing != "" {
				api.setRRSet("test.com", "_sip._udp.test.com", "SRV", tt.existing)
			}
			p := newTestProvider(t, api)

			err := p.client.UpdateRRSet(context.Background(), "test.com", "_sip._udp.test.com", "SRV", tt.contents, nil, 0)
			if err != nil {
				t.Fatalf("UpdateRRSet: %v", err)
			}
			var got []string
			for _, w := range api.writes() {
				got = append(got, requestLine(w))
			}
			if !reflect.DeepEqual(got, tt.wantWrites) {
				t.Fatalf("writes = %q, want %q", got, tt.wantWrites)
			}
			if tt.wantBody != nil {
				if body := api.writes()[len(got)-1].Body; !reflect.DeepEqual(body, tt.wantBody) {
					t.Errorf("body:\n got  %v\n want %v", body, tt.wantBody)
				}
			}
		})
	}
}

func TestGcoreClient_UpdateRRSet_deleteNotFoundIsNotAnError(t *testing.T) {
	api := newFakeAPI(t, "test.com")
	api.setRRSet("test.com", "my.test.com", "A", `{"ttl": 10, "resource_records": [{"content": ["1.1.1.1"], "enabled": true}]}`)
	api.override = func(r *http.Request) int {
		if r.Method == http.MethodDelete {
			return http.StatusNotFound
		}
		return 0
	}
	p := newTestProvider(t, api)

	if err := p.client.UpdateRRSet(context.Background(), "test.com", "my.test.com", "A", []string{"1.1.1.1"}, nil, 0); err != nil {
		t.Fatalf("UpdateRRSet: %v", err)
	}
}

func TestGcoreClient_getErrorIsReturnedWithoutWrite(t *testing.T) {
	api := newFakeAPI(t, "test.com")
	api.override = func(r *http.Request) int { return http.StatusBadRequest }
	p := newTestProvider(t, api)
	ctx := context.Background()

	if err := p.client.UpdateRRSet(ctx, "test.com", "my.test.com", "A", nil, []string{"1.1.1.1"}, 10); err == nil {
		t.Error("UpdateRRSet add: want error")
	}
	if err := p.client.UpdateRRSet(ctx, "test.com", "my.test.com", "A", []string{"1.1.1.1"}, nil, 0); err == nil {
		t.Error("UpdateRRSet remove: want error")
	}
	if w := api.writes(); len(w) != 0 {
		t.Errorf("writes = %+v, want none", w)
	}
}

func TestGcoreClient_retryKeepsUserAgent(t *testing.T) {
	api := newFakeAPI(t, "test.com")
	failed := false
	api.override = func(r *http.Request) int {
		if !failed && r.Method == http.MethodGet {
			failed = true
			return http.StatusServiceUnavailable
		}
		return 0
	}
	p := newTestProvider(t, api)

	if err := p.client.UpdateRRSet(context.Background(), "test.com", "my.test.com", "A", nil, []string{"1.1.1.1"}, 10); err != nil {
		t.Fatalf("UpdateRRSet: %v", err)
	}
	// The User-Agent of every request, the retried one included, is checked in fakeAPI.ServeHTTP.
	var got []string
	for _, r := range api.reqs {
		got = append(got, requestLine(r))
	}
	want := []string{
		"GET /dns/v2/zones/test.com/my.test.com/A",
		"GET /dns/v2/zones/test.com/my.test.com/A",
		"POST /dns/v2/zones/test.com/my.test.com/A",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("requests = %q, want %q", got, want)
	}
}

func TestGcoreClient_AllZonesWithRecords_nameFilter(t *testing.T) {
	var query []string
	api := newFakeAPI(t, "test.com")
	api.setRRSet("test.com", "my.test.com", "TXT", `{"ttl": 10, "resource_records": [{"content": ["heritage=external-dns"], "enabled": true}]}`)
	api.override = func(r *http.Request) int {
		if r.URL.Path == "/dns/v2/zones" {
			query = r.URL.Query()["name"]
		}
		return 0
	}
	p := newTestProvider(t, api)

	zones, err := p.client.AllZonesWithRecords(context.Background(), []string{"test.com", ".test.com"})
	if err != nil {
		t.Fatalf("AllZonesWithRecords: %v", err)
	}
	if want := []string{"test.com", ".test.com"}; !reflect.DeepEqual(query, want) {
		t.Errorf("name query = %q, want %q", query, want)
	}
	want := []zone{{Name: "test.com", Records: []zoneRecord{
		{Name: "my.test.com", Type: "TXT", TTL: 10, ShortAnswers: []string{"heritage=external-dns"}},
	}}}
	if !reflect.DeepEqual(zones, want) {
		t.Errorf("zones = %+v, want %+v", zones, want)
	}
}

func Test_apiBaseURL(t *testing.T) {
	tests := map[string]string{
		"https://api.gcore.com/dns":     "https://api.gcore.com",
		"https://api.gcore.com/dns/":    "https://api.gcore.com",
		"https://api.gcore.com":         "https://api.gcore.com",
		"https://api.gcore.com/":        "https://api.gcore.com",
		"http://127.0.0.1:8080/gw/dns":  "http://127.0.0.1:8080/gw",
		"https://api.gcore.com/dnsx":    "https://api.gcore.com/dnsx",
		"https://api.preprod.world/dns": "https://api.preprod.world",
	}
	for in, want := range tests {
		got, err := apiBaseURL(in)
		if err != nil {
			t.Errorf("apiBaseURL(%q): %v", in, err)
			continue
		}
		if got.String() != want {
			t.Errorf("apiBaseURL(%q) = %q, want %q", in, got, want)
		}
	}
	if _, err := apiBaseURL("http://[::1"); err == nil {
		t.Error("apiBaseURL(invalid): want error")
	}
}

func Test_userAgentMiddleware_emptyVersion(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("User-Agent", "Gcore/Go 0.65.0")
	_, _ = userAgentMiddleware("")(req, func(r *http.Request) (*http.Response, error) { return nil, nil })
	if got, want := req.Header.Get("User-Agent"), "external-dns-gcore-webhook/unknown Gcore/Go 0.65.0"; got != want {
		t.Errorf("User-Agent = %q, want %q", got, want)
	}
}

func Test_validRecordType(t *testing.T) {
	for _, rt := range []string{"A", "AAAA", "CNAME", "TXT", "SRV", "MX", "NS", "CAA", "HTTPS", "SVCB"} {
		if !validRecordType(rt) {
			t.Errorf("validRecordType(%q) = false", rt)
		}
	}
	for _, rt := range []string{"", "a", "1A", "A/../../other.com/www.other.com/A", "A?x=1", "A#f", "A B", "TOOLONGTYPE1"} {
		if validRecordType(rt) {
			t.Errorf("validRecordType(%q) = true", rt)
		}
	}
}

// TestProvider_invalidRecordTypeIsSkipped checks that a record type that would
// change the API path never reaches the API on any ApplyChanges path.
func TestProvider_invalidRecordTypeIsSkipped(t *testing.T) {
	const badType = "A/../../other.com/www.other.com/A"
	api := newFakeAPI(t, "test.com")
	p := newTestProvider(t, api)

	err := p.ApplyChanges(context.Background(), &plan.Changes{
		Create:    []*endpoint.Endpoint{endpoint.NewEndpointWithTTL("a.test.com", badType, 10, "1.1.1.1")},
		Delete:    []*endpoint.Endpoint{endpoint.NewEndpointWithTTL("b.test.com", badType, 10, "1.1.1.1")},
		UpdateOld: []*endpoint.Endpoint{endpoint.NewEndpointWithTTL("c.test.com", badType, 10, "1.1.1.1")},
		UpdateNew: []*endpoint.Endpoint{endpoint.NewEndpointWithTTL("c.test.com", badType, 10, "1.2.3.4")},
	})
	if err != nil {
		t.Fatalf("ApplyChanges: %v", err)
	}
	for _, r := range api.reqs {
		if r.Path != "/dns/v2/zones" && r.Path != "/dns/v2/zones/test.com" {
			t.Errorf("unexpected request %s", requestLine(r))
		}
	}

	adjusted, err := p.AdjustEndpoints([]*endpoint.Endpoint{
		endpoint.NewEndpointWithTTL("a.test.com", badType, 10, "1.1.1.1"),
		endpoint.NewEndpointWithTTL("a.test.com", "A", 10, "1.1.1.1"),
	})
	if err != nil {
		t.Fatalf("AdjustEndpoints: %v", err)
	}
	if len(adjusted) != 1 || adjusted[0].RecordType != "A" {
		t.Errorf("AdjustEndpoints = %v, want only the A record", adjusted)
	}
}

// TestGcoreClient_UpdateRRSet_addIdempotent checks that adding values the RRset
// already has does not write duplicates, which the API rejects: a retry after
// a failed or timed-out write must succeed.
func TestGcoreClient_UpdateRRSet_addIdempotent(t *testing.T) {
	const existing = `{"ttl": 120, "resource_records": [
		{"content": ["heritage=external-dns,external-dns/owner=default"], "enabled": true},
		{"content": ["v=spf1 -all"], "enabled": false}]}`
	tests := []struct {
		name       string
		values     []string
		ttl        int
		wantWrites []string
		wantBody   map[string]any // body of the PUT, when not nil
	}{
		{
			name:   "all values present, same ttl: no write",
			values: []string{"heritage=external-dns,external-dns/owner=default"},
			ttl:    120,
		},
		{
			name:       "present but disabled: enabled, no duplicate",
			values:     []string{"v=spf1 -all"},
			ttl:        120,
			wantWrites: []string{"PUT /dns/v2/zones/test.com/my.test.com/TXT"},
			wantBody: map[string]any{
				"ttl": float64(120),
				"resource_records": []any{
					map[string]any{"content": []any{"heritage=external-dns,external-dns/owner=default"}, "enabled": true},
					map[string]any{"content": []any{"v=spf1 -all"}, "enabled": true},
				},
			},
		},
		{
			name:       "one new and one present: only the new one is added",
			values:     []string{"heritage=external-dns,external-dns/owner=default", "new"},
			ttl:        120,
			wantWrites: []string{"PUT /dns/v2/zones/test.com/my.test.com/TXT"},
			wantBody: map[string]any{
				"ttl": float64(120),
				"resource_records": []any{
					map[string]any{"content": []any{"new"}, "enabled": true},
					map[string]any{"content": []any{"heritage=external-dns,external-dns/owner=default"}, "enabled": true},
					map[string]any{"content": []any{"v=spf1 -all"}, "enabled": false},
				},
			},
		},
		{
			name:       "all values present, new ttl: ttl updated",
			values:     []string{"heritage=external-dns,external-dns/owner=default"},
			ttl:        300,
			wantWrites: []string{"PUT /dns/v2/zones/test.com/my.test.com/TXT"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			api := newFakeAPI(t, "test.com")
			api.setRRSet("test.com", "my.test.com", "TXT", existing)
			p := newTestProvider(t, api)

			if err := p.client.UpdateRRSet(context.Background(), "test.com", "my.test.com", "TXT", nil, tt.values, tt.ttl); err != nil {
				t.Fatalf("UpdateRRSet: %v", err)
			}
			var got []string
			for _, w := range api.writes() {
				got = append(got, requestLine(w))
			}
			if !reflect.DeepEqual(got, tt.wantWrites) {
				t.Fatalf("writes = %q, want %q", got, tt.wantWrites)
			}
			if tt.wantBody != nil {
				if body := api.writes()[0].Body; !reflect.DeepEqual(body, tt.wantBody) {
					t.Errorf("PUT body:\n got  %v\n want %v", body, tt.wantBody)
				}
			}
		})
	}
}

// TestProvider_ApplyChanges_retryAfterPartialCreate replays the stand failure:
// the TXT ownership record was written, the run failed, and external-dns sends
// the same Create again. The second run must succeed without a duplicate.
func TestProvider_ApplyChanges_retryAfterPartialCreate(t *testing.T) {
	api := newFakeAPI(t, "test.com")
	api.setRRSet("test.com", "my.test.com", "TXT",
		`{"ttl": 10, "resource_records": [{"content": ["heritage=external-dns,external-dns/owner=default"], "enabled": true}]}`)
	p := newTestProvider(t, api)

	err := p.ApplyChanges(context.Background(), &plan.Changes{
		Create: []*endpoint.Endpoint{
			endpoint.NewEndpointWithTTL("my.test.com", "TXT", 10, `"heritage=external-dns,external-dns/owner=default"`),
			endpoint.NewEndpointWithTTL("my.test.com", "A", 10, "1.1.1.1"),
		},
	})
	if err != nil {
		t.Fatalf("ApplyChanges: %v", err)
	}
	var got []string
	for _, w := range api.writes() {
		got = append(got, requestLine(w))
	}
	if want := []string{"POST /dns/v2/zones/test.com/my.test.com/A"}; !reflect.DeepEqual(got, want) {
		t.Errorf("writes = %q, want %q", got, want)
	}
}

// TestProvider_ApplyChanges_dryRunDoesNotWrite checks that a dry run only reads
// the zone list on every ApplyChanges path.
func TestProvider_ApplyChanges_dryRunDoesNotWrite(t *testing.T) {
	api := newFakeAPI(t, "test.com")
	api.setRRSet("test.com", "b.test.com", "A", `{"ttl": 10, "resource_records": [{"content": ["1.1.1.1"], "enabled": true}]}`)
	api.setRRSet("test.com", "c.test.com", "A", `{"ttl": 10, "resource_records": [{"content": ["1.1.1.1"], "enabled": true}]}`)
	p := newTestProvider(t, api)
	p.dryRun = true

	err := p.ApplyChanges(context.Background(), &plan.Changes{
		Create:    []*endpoint.Endpoint{endpoint.NewEndpointWithTTL("a.test.com", "A", 10, "1.1.1.1")},
		Delete:    []*endpoint.Endpoint{endpoint.NewEndpointWithTTL("b.test.com", "A", 10, "1.1.1.1")},
		UpdateOld: []*endpoint.Endpoint{endpoint.NewEndpointWithTTL("c.test.com", "A", 10, "1.1.1.1")},
		UpdateNew: []*endpoint.Endpoint{endpoint.NewEndpointWithTTL("c.test.com", "A", 10, "1.2.3.4")},
	})
	if err != nil {
		t.Fatalf("ApplyChanges: %v", err)
	}
	for _, r := range api.reqs {
		if r.Path != "/dns/v2/zones" && r.Path != "/dns/v2/zones/test.com" {
			t.Errorf("unexpected request %s", requestLine(r))
		}
	}
}

// TestGcoreClient_ZoneNames_pages checks that zone listing follows every page,
// past the 10 pages the previous SDK stopped at.
func TestGcoreClient_ZoneNames_pages(t *testing.T) {
	const total = 11*zonesPageLimit + 1
	var pages int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pages++
		offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		zones := []map[string]any{}
		for i := offset; i < total && i < offset+zonesPageLimit; i++ {
			zones = append(zones, map[string]any{"name": "z" + strconv.Itoa(i) + ".com"})
		}
		writeJSON(w, map[string]any{"zones": zones, "total_amount": total})
	}))
	t.Cleanup(srv.Close)
	p, err := NewProvider(endpoint.DomainFilter{}, srv.URL, testAPIKey, "v1.2.3", false)
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}

	names, err := p.client.ZoneNames(context.Background(), nil)
	if err != nil {
		t.Fatalf("ZoneNames: %v", err)
	}
	if len(names) != total || names[total-1] != "z"+strconv.Itoa(total-1)+".com" {
		t.Errorf("got %d zones, want %d", len(names), total)
	}
	if pages != 12 {
		t.Errorf("pages = %d, want 12", pages)
	}
}

// TestGcoreClient_writesAreNotRetried checks that a failed RRset write is sent
// once: the next external-dns run reads the RRset and writes again if needed.
func TestGcoreClient_writesAreNotRetried(t *testing.T) {
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
		t.Run(method, func(t *testing.T) {
			api := newFakeAPI(t, "test.com")
			if method != http.MethodPost {
				api.setRRSet("test.com", "my.test.com", "A", `{"ttl": 10, "resource_records": [
					{"content": ["1.1.1.1"], "enabled": true}, {"content": ["1.1.1.2"], "enabled": true}]}`)
			}
			api.override = func(r *http.Request) int {
				if r.Method == method {
					return http.StatusServiceUnavailable
				}
				return 0
			}
			p := newTestProvider(t, api)

			remove, add := []string(nil), []string{"1.1.1.3"}
			if method == http.MethodDelete {
				remove, add = []string{"1.1.1.1", "1.1.1.2"}, nil
			}
			if err := p.client.UpdateRRSet(context.Background(), "test.com", "my.test.com", "A", remove, add, 10); err == nil {
				t.Fatal("UpdateRRSet: want error")
			}
			if w := api.writes(); len(w) != 1 || w[0].Method != method {
				t.Errorf("writes = %+v, want one %s", w, method)
			}
		})
	}
}

// TestProvider_ApplyChanges_ttlOnlyUpdate checks that an update that changes
// only the TTL is written; before, external-dns planned it on every loop.
func TestProvider_ApplyChanges_ttlOnlyUpdate(t *testing.T) {
	api := newFakeAPI(t, "test.com")
	api.setRRSet("test.com", "my.test.com", "A", `{"ttl": 10, "resource_records": [{"content": ["1.1.1.1"], "enabled": true}]}`)
	api.setRRSet("test.com", "same.test.com", "A", `{"ttl": 10, "resource_records": [{"content": ["1.1.1.1"], "enabled": true}]}`)
	p := newTestProvider(t, api)

	err := p.ApplyChanges(context.Background(), &plan.Changes{
		UpdateOld: []*endpoint.Endpoint{
			endpoint.NewEndpointWithTTL("my.test.com", "A", 10, "1.1.1.1"),
			endpoint.NewEndpointWithTTL("same.test.com", "A", 10, "1.1.1.1"),
		},
		UpdateNew: []*endpoint.Endpoint{
			endpoint.NewEndpointWithTTL("my.test.com", "A", 300, "1.1.1.1"),
			endpoint.NewEndpointWithTTL("same.test.com", "A", 10, "1.1.1.1"),
		},
	})
	if err != nil {
		t.Fatalf("ApplyChanges: %v", err)
	}
	writes := api.writes()
	if len(writes) != 1 || requestLine(writes[0]) != "PUT /dns/v2/zones/test.com/my.test.com/A" {
		t.Fatalf("writes = %+v, want one PUT of my.test.com", writes)
	}
	want := map[string]any{
		"ttl":              float64(300),
		"resource_records": []any{map[string]any{"content": []any{"1.1.1.1"}, "enabled": true}},
	}
	if !reflect.DeepEqual(writes[0].Body, want) {
		t.Errorf("PUT body:\n got  %v\n want %v", writes[0].Body, want)
	}
	for _, r := range api.reqs {
		if strings.Contains(r.Path, "same.test.com") {
			t.Errorf("unexpected request %s", requestLine(r))
		}
	}
}

// TestProvider_ApplyChanges_invalidValueIsSkipped checks that a value that
// cannot be converted to API content is skipped and the valid ones are written.
func TestProvider_ApplyChanges_invalidValueIsSkipped(t *testing.T) {
	api := newFakeAPI(t, "test.com")
	p := newTestProvider(t, api)

	err := p.ApplyChanges(context.Background(), &plan.Changes{
		Create: []*endpoint.Endpoint{
			endpoint.NewEndpointWithTTL("_sip._udp.test.com", "SRV", 10, "10 20 5060 sip1.test.com.", "sip2.test.com."),
		},
	})
	if err != nil {
		t.Fatalf("ApplyChanges: %v", err)
	}
	writes := api.writes()
	if len(writes) != 1 || requestLine(writes[0]) != "POST /dns/v2/zones/test.com/_sip._udp.test.com/SRV" {
		t.Fatalf("writes = %+v, want one POST", writes)
	}
	want := []any{map[string]any{"content": []any{float64(10), float64(20), float64(5060), "sip1.test.com"}, "enabled": true}}
	if got := writes[0].Body["resource_records"]; !reflect.DeepEqual(got, want) {
		t.Errorf("records:\n got  %v\n want %v", got, want)
	}
}

// TestProvider_ApplyChanges_badNumberIsSkipped checks that a value with a
// number that does not parse is skipped, not written with a 0.
func TestProvider_ApplyChanges_badNumberIsSkipped(t *testing.T) {
	api := newFakeAPI(t, "test.com")
	p := newTestProvider(t, api)

	err := p.ApplyChanges(context.Background(), &plan.Changes{
		Create: []*endpoint.Endpoint{
			endpoint.NewEndpointWithTTL("test.com", "MX", 10, "10 mail1.test.com.", "abc mail2.test.com."),
		},
	})
	if err != nil {
		t.Fatalf("ApplyChanges: %v", err)
	}
	writes := api.writes()
	if len(writes) != 1 || requestLine(writes[0]) != "POST /dns/v2/zones/test.com/test.com/MX" {
		t.Fatalf("writes = %+v, want one POST", writes)
	}
	want := []any{map[string]any{"content": []any{float64(10), "mail1.test.com"}, "enabled": true}}
	if got := writes[0].Body["resource_records"]; !reflect.DeepEqual(got, want) {
		t.Errorf("records:\n got  %v\n want %v", got, want)
	}
}
