/*
Copyright 2017 The Kubernetes Authors.
Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at
    http://www.apache.org/licenses/LICENSE-2.0
Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package gcoreprovider

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/G-Core/gcore-go/option"
	log "github.com/sirupsen/logrus"
	"golang.org/x/sync/errgroup"
	"sigs.k8s.io/external-dns/endpoint"
	"sigs.k8s.io/external-dns/plan"
	"sigs.k8s.io/external-dns/provider"
)

const (
	ProviderName = "gcore"
	EnvAPIURL    = "GCORE_API_URL"
	EnvAPIToken  = "GCORE_PERMANENT_API_TOKEN"
	logDryRun    = "[DryRun] "
	maxTimeout   = 60 * time.Second
	// requestTimeout bounds one API request attempt. The previous SDK used 10s;
	// RRset writes on a large zone took close to and over 10s on a test stand.
	// An attempt that hits the timeout is not retried.
	requestTimeout = 20 * time.Second
	userAgentName  = "external-dns-gcore-webhook"
)

type DnsProvider struct {
	provider.BaseProvider
	client dnsManager
	dryRun bool
}

// NewProvider creates the Gcore DNS provider. apiUrl overrides the API root
// (default https://api.gcore.com); version is the webhook version used in the
// User-Agent header.
func NewProvider(domainFilter endpoint.DomainFilter, apiUrl, apiKey, version string, dryRun bool) (*DnsProvider, error) {
	log.Infof("%s: starting init provider: filters=%+v , dryRun=%v",
		ProviderName, domainFilter.Filters, dryRun)
	defer log.Infof("%s: finishing init provider", ProviderName)
	if apiKey == "" {
		return nil, EnvError("empty " + EnvAPIToken)
	}
	opts := []option.RequestOption{
		option.WithEnvironmentProduction(),
		option.WithAPIKey(apiKey),
		option.WithRequestTimeout(requestTimeout),
		option.WithMiddleware(userAgentMiddleware(version)),
	}
	if apiUrl != "" {
		baseURL, err := apiBaseURL(apiUrl)
		if err != nil {
			return nil, err
		}
		log.Infof("%s: using API URL %s", ProviderName, baseURL.Redacted())
		opts = append(opts, option.WithBaseURL(baseURL.String()))
	}
	return &DnsProvider{
		client: newGcoreClient(opts...),
		dryRun: dryRun,
	}, nil
}

// apiBaseURL parses the GCORE_API_URL value. The value is the API root. A
// trailing "/dns" segment is removed: the previous SDK expected the DNS API
// root there, and gcore-go adds "dns/" to every path itself.
func apiBaseURL(apiUrl string) (*url.URL, error) {
	u, err := url.Parse(apiUrl)
	if err != nil {
		return nil, fmt.Errorf("failed parsing %s url: %w", EnvAPIURL, err)
	}
	u.Path = strings.TrimSuffix(strings.TrimRight(u.Path, "/"), "/dns")
	u.RawPath = ""
	return u, nil
}

// userAgentMiddleware prefixes the SDK User-Agent ("Gcore/Go <sdk-version>")
// with the webhook name and version.
func userAgentMiddleware(version string) option.Middleware {
	if version == "" {
		version = "unknown"
	}
	prefix := userAgentName + "/" + version
	return func(req *http.Request, next option.MiddlewareNext) (*http.Response, error) {
		req.Header.Set("User-Agent", strings.TrimSpace(prefix+" "+req.Header.Get("User-Agent")))
		return next(req)
	}
}

func (p *DnsProvider) Records(rootCtx context.Context) ([]*endpoint.Endpoint, error) {
	log.Infof("%s: Records: starting get records", ProviderName)
	filters := p.GetDomainFilter().Filters
	if len(filters) == 0 {
		filters = nil
	}
	log.Debugf("%s: Records: filters: len=%d %v", ProviderName, len(filters), filters)
	ctx, cancel := p.ctxWithMyTimeout(rootCtx)
	defer cancel()
	zs, err := p.client.AllZonesWithRecords(ctx, filters)
	if err != nil {
		return nil, fmt.Errorf("%s: records: %w", ProviderName, err)
	}
	zoneCount := map[string]int{}
	result := make([]*endpoint.Endpoint, 0)
	skipped := 0
	for _, z := range zs {
		zoneCount[z.Name] = len(z.Records)
		for _, r := range z.Records {
			if !provider.SupportedRecordType(r.Type) {
				skipped++
				continue
			}
			if r.Type == endpoint.RecordTypeTXT {
				for i, answer := range r.ShortAnswers {
					r.ShortAnswers[i] = escapeOwnershipTXTRecordValue(answer)
				}
			}
			result = append(result,
				endpoint.NewEndpointWithTTL(r.Name, r.Type, endpoint.TTL(r.TTL), r.ShortAnswers...))
		}
	}
	log.Debugf("%s: Records: ZonesWithRecords: zoneCount=%d %v", ProviderName, len(zoneCount), zoneCount)
	defer log.Debugf("%s: Records: finishing get records: skipped=%d result=%d: %v", ProviderName, skipped, len(result), result)
	return result, nil
}

func (p *DnsProvider) ApplyChanges(rootCtx context.Context, changes *plan.Changes) error {
	if !changes.HasChanges() {
		return nil
	}
	log.Infof("%s: ApplyChanges createLen=%d, deleteLen=%d, updateOldLen=%d, updateNewLen=%d",
		ProviderName, len(changes.Create), len(changes.Delete), len(changes.UpdateOld), len(changes.UpdateNew))
	ctx, cancel := p.ctxWithMyTimeout(rootCtx)
	defer cancel()
	gr, _ := errgroup.WithContext(ctx)
	extractZone := p.zoneFromDNSNameGetter()
	applied := map[string]int{}
	// apply removes and adds targets of one endpoint with one RRset write, so an
	// update that replaces every target keeps the RRset and its meta and pickers.
	// A ttl above 0 is applied to the RRset; 0 keeps its TTL.
	apply := func(action string, ep *endpoint.Endpoint, remove, add endpoint.Targets, ttl int) {
		zone := extractZone(ep.DNSName)
		if zone == "" {
			return
		}
		if !validDNSName(ep.DNSName) || !validRecordType(ep.RecordType) {
			log.Warnf("%s: skipping change with invalid DNS name %q or record type %q",
				ProviderName, ep.DNSName, ep.RecordType)
			return
		}
		add = parsableTargets(ep, add)
		if len(remove) == 0 && len(add) == 0 && ttl <= 0 {
			return
		}
		applied[action] += len(remove) + len(add)
		msg := fmt.Sprintf("%s %s %s remove=%v add=%v ttl=%d", action, ep.DNSName, ep.RecordType, remove, add, ttl)
		if p.dryRun {
			log.Info(logDryRun + msg)
			return
		}
		log.Debug(msg)
		gr.Go(func() error {
			return errSafeWrap(msg, p.client.UpdateRRSet(ctx, zone, ep.DNSName, ep.RecordType,
				unescapeTargets(remove), unescapeTargets(add), ttl))
		})
	}
	for _, ep := range changes.UpdateNew {
		remove, add := unexistingTargets(ep, changes.UpdateOld, false), unexistingTargets(ep, changes.UpdateOld, true)
		ttl := 0
		if len(remove) > 0 || len(add) > 0 || ttlChanged(ep, changes.UpdateOld) {
			ttl = int(ep.RecordTTL)
		}
		apply("update", ep, remove, add, ttl)
	}
	for _, ep := range changes.Delete {
		apply("delete", ep, ep.Targets, nil, 0)
	}
	for _, ep := range changes.Create {
		apply("create", ep, nil, ep.Targets, int(ep.RecordTTL))
	}
	if err := gr.Wait(); err != nil {
		return fmt.Errorf("%s: apply changes: %w", ProviderName, err)
	}
	log.Infof("%s: finishing apply changes created=%d, deleted=%d, updated=%d",
		ProviderName, applied["create"], applied["delete"], applied["update"])
	return nil
}

func (p *DnsProvider) GetDomainFilter() endpoint.DomainFilter {
	log.Debugf("%s: GetDomainFilter", ProviderName)
	names, err := p.client.ZoneNames(context.Background(), nil)
	if err != nil {
		log.Errorf("%s: ERROR GetDomainFilter: %v", ProviderName, err)
		return endpoint.DomainFilter{}
	}
	domains := make([]string, 0, 2*len(names))
	for _, name := range names {
		domains = append(domains, name, "."+name)
	}
	defer log.Debugf("%s: GetDomainFilter: %+v", ProviderName, domains)
	return endpoint.NewDomainFilter(domains)
}

func (p *DnsProvider) AdjustEndpoints(endpoints []*endpoint.Endpoint) ([]*endpoint.Endpoint, error) {
	adjusted := make([]*endpoint.Endpoint, 0, len(endpoints))
	for _, ep := range endpoints {
		if ep == nil {
			continue
		}
		if !validDNSName(ep.DNSName) || !validRecordType(ep.RecordType) {
			log.Warnf("%s: dropping endpoint with invalid DNS name %q or record type %q",
				ProviderName, ep.DNSName, ep.RecordType)
			continue
		}
		adjusted = append(adjusted, ep)
	}
	return adjusted, nil
}

// validDNSName reports whether name is a plain hostname safe to embed in the
// Gcore API path. It rejects "/", "..", "?", "#", whitespace and any byte
// outside the DNS allowlist: the SDK puts the name into the path as is, and URL
// resolution collapses "../", which redirects the write out of the intended zone.
func validDNSName(name string) bool {
	name = strings.TrimSuffix(name, ".")
	if name == "" || len(name) > 253 {
		return false
	}
	for i, label := range strings.Split(name, ".") {
		// An empty label rejects "..", a leading dot and a trailing dot.
		if label == "" || len(label) > 63 {
			return false
		}
		// A wildcard is only meaningful as the leftmost label.
		if label == "*" {
			if i != 0 {
				return false
			}
			continue
		}
		for _, r := range label {
			switch {
			case r >= 'a' && r <= 'z',
				r >= 'A' && r <= 'Z',
				r >= '0' && r <= '9',
				r == '-', r == '_':
			default:
				return false
			}
		}
	}
	return true
}

// validRecordType reports whether recordType is safe to embed in the Gcore API
// path: 1-10 upper-case letters or digits, starting with a letter (A, AAAA,
// CNAME, TXT, ...). Like the name, the type is put into the path as is.
func validRecordType(recordType string) bool {
	if recordType == "" || len(recordType) > 10 {
		return false
	}
	for i, r := range recordType {
		switch {
		case r >= 'A' && r <= 'Z':
		case r >= '0' && r <= '9' && i > 0:
		default:
			return false
		}
	}
	return true
}

func (p *DnsProvider) PropertyValuesEqual(_ string, previous string, current string) bool {
	return previous == current
}

func (p *DnsProvider) zoneFromDNSNameGetter() func(name string) (zone string) {
	existingZones := p.GetDomainFilter()
	search := make(map[string]string)
	for _, zone := range existingZones.Filters {
		search[zone] = strings.Trim(zone, ".")
	}
	return func(name string) (zone string) {
		for _, possibleZone := range extractAllZones(name) {
			if result, ok := search[possibleZone]; ok {
				return result
			}
		}
		return ""
	}
}

func (p *DnsProvider) ctxWithMyTimeout(rootCtx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(context.Background(), maxTimeout)
	go func() {
		select {
		case <-rootCtx.Done():
			ctxErr := rootCtx.Err()
			if ctxErr != nil && strings.Contains(ctxErr.Error(), "deadline exceeded") {
				return
			}
			log.Warningf("%s: ctx done: %v", ProviderName, ctxErr)
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx, cancel
}

func extractAllZones(dnsName string) []string {
	parts := strings.Split(strings.Trim(dnsName, "."), ".")
	if len(parts) < 2 {
		return nil
	}

	var zones []string
	for i := 0; i < len(parts)-1; i++ {
		zones = append(zones, strings.Join(parts[i:], "."))
	}

	return zones
}

func errSafeWrap(msg string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s: %w", msg, err)
}

func unexistingTargets(existing *endpoint.Endpoint,
	toCompare []*endpoint.Endpoint, diffFromExisting bool) endpoint.Targets {
	for _, compare := range toCompare {
		if compare.RecordType != existing.RecordType || compare.DNSName != existing.DNSName {
			continue
		}
		result := endpoint.Targets{}
		if diffFromExisting {
			for _, fromTar := range existing.Targets {
				exist := false
				for _, curTar := range compare.Targets {
					if curTar == fromTar {
						exist = true
						break
					}
				}
				if exist {
					continue
				}
				result = append(result, fromTar)
			}
		} else {
			for _, fromTar := range compare.Targets {
				exist := false
				for _, curTar := range existing.Targets {
					if curTar == fromTar {
						exist = true
						break
					}
				}
				if exist {
					continue
				}
				result = append(result, fromTar)
			}
		}
		return result
	}
	return nil
}

// EnvError description
type EnvError string

func (e EnvError) Error() string {
	return fmt.Sprintf("invalid environment var: %s", string(e))
}

func escapeOwnershipTXTRecordValue(value string) string {
	if strings.HasPrefix(value, "heritage=") {
		return fmt.Sprintf("\"%s\"", value)
	}
	return value
}

func unescapeOwnershipTXTRecordValue(value string) string {
	if strings.HasPrefix(value, "\"") && strings.HasSuffix(value, "\"") && strings.HasPrefix(value, "\"heritage=") {
		return value[1 : len(value)-1]
	}
	return value
}

// ttlChanged reports whether ep has another TTL than its version in old.
func ttlChanged(ep *endpoint.Endpoint, old []*endpoint.Endpoint) bool {
	for _, o := range old {
		if o.DNSName == ep.DNSName && o.RecordType == ep.RecordType {
			return o.RecordTTL != ep.RecordTTL
		}
	}
	return false
}

// parsableTargets drops the targets that cannot be converted to API content,
// such as an MX value without a priority: the API rejects the whole RRset write
// when one record has no content.
func parsableTargets(ep *endpoint.Endpoint, targets endpoint.Targets) endpoint.Targets {
	parsable := make(endpoint.Targets, 0, len(targets))
	for _, t := range targets {
		if len(contentFromValue(ep.RecordType, unescapeOwnershipTXTRecordValue(t))) == 0 {
			log.Warnf("%s: skipping invalid %s value %q of %s", ProviderName, ep.RecordType, t, ep.DNSName)
			continue
		}
		parsable = append(parsable, t)
	}
	return parsable
}

// unescapeTargets returns the targets as API values.
func unescapeTargets(targets endpoint.Targets) []string {
	values := make([]string, 0, len(targets))
	for _, t := range targets {
		values = append(values, unescapeOwnershipTXTRecordValue(t))
	}
	return values
}
