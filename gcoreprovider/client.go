package gcoreprovider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/G-Core/gcore-go/dns"
	"github.com/G-Core/gcore-go/option"
	"github.com/G-Core/gcore-go/packages/param"
	"golang.org/x/sync/errgroup"
)

const (
	zonesPageLimit = 1000
	// zonesMaxPages caps zone listing like the previous SDK did (10 x 1000 zones).
	zonesMaxPages = 10
)

// zone is a DNS zone with the short form of its records.
type zone struct {
	Name    string
	Records []zoneRecord
}

// zoneRecord is one RRset of a zone as listed by the zone details endpoint.
type zoneRecord struct {
	Name         string
	Type         string
	TTL          int64
	ShortAnswers []string
}

// resourceRecord is one record of an RRset.
type resourceRecord struct {
	Content []any
	Enabled bool
	Meta    map[string]any
}

type dnsManager interface {
	AddZoneRRSet(ctx context.Context, zone, recordName, recordType string, values []resourceRecord, ttl int) error
	AllZonesWithRecords(ctx context.Context, nameFilters []string) ([]zone, error)
	DeleteRRSetRecord(ctx context.Context, zone, name, recordType string, contents ...string) error
	UpdateRRSet(ctx context.Context, zone, name, recordType string, remove []string, add []resourceRecord, ttl int) error
}

// gcoreClient implements dnsManager on top of the gcore-go DNS service. It keeps
// the read-modify-write behaviour of the previous SDK, which gcore-go does not
// provide: gcore-go maps one method to one API request.
type gcoreClient struct {
	zones *dns.ZoneService
}

func newGcoreClient(opts ...option.RequestOption) *gcoreClient {
	zones := dns.NewZoneService(opts...)
	return &gcoreClient{zones: &zones}
}

// AllZonesWithRecords lists zones matching nameFilters (all zones when nil) and
// fetches the records of each zone.
func (c *gcoreClient) AllZonesWithRecords(ctx context.Context, nameFilters []string) ([]zone, error) {
	var names []string
	for page := 0; page < zonesMaxPages; page++ {
		res, err := c.zones.List(ctx, dns.ZoneListParams{
			Name:   nameFilters,
			Limit:  param.NewOpt[int64](zonesPageLimit),
			Offset: param.NewOpt(int64(page * zonesPageLimit)),
		})
		if err != nil {
			return nil, fmt.Errorf("list zones: %w", err)
		}
		for _, z := range res.Zones {
			names = append(names, z.Name)
		}
		if len(res.Zones) < zonesPageLimit {
			break
		}
	}

	zones := make([]zone, len(names))
	gr, grCtx := errgroup.WithContext(ctx)
	for i, name := range names {
		gr.Go(func() error {
			z, err := c.zones.Get(grCtx, name)
			if err != nil {
				return fmt.Errorf("get zone %s: %w", name, err)
			}
			records := make([]zoneRecord, 0, len(z.Records))
			for _, r := range z.Records {
				records = append(records, zoneRecord{
					Name:         r.Name,
					Type:         r.Type,
					TTL:          r.Ttl,
					ShortAnswers: r.ShortAnswers,
				})
			}
			zones[i] = zone{Name: z.Name, Records: records}
			return nil
		})
	}
	if err := gr.Wait(); err != nil {
		return nil, fmt.Errorf("zone info: %w", err)
	}
	return zones, nil
}

// AddZoneRRSet creates the RRset or adds the missing values to the existing one.
// The existing records, their enabled state and meta, and the RRset meta and
// pickers are kept.
func (c *gcoreClient) AddZoneRRSet(ctx context.Context, zone, recordName, recordType string,
	values []resourceRecord, ttl int) error {
	zone, recordName = strings.Trim(zone, "."), strings.Trim(recordName, ".")

	current, err := c.zones.Rrsets.Get(ctx, recordType, dns.ZoneRrsetGetParams{ZoneName: zone, RrsetName: recordName})
	if isNotFound(err) {
		return c.create(ctx, zone, recordName, recordType, values, ttl)
	}
	if err != nil {
		return fmt.Errorf("get rrset %s %s: %w", recordName, recordType, err)
	}

	// Add only values the RRset does not have yet: the API rejects an RRset with
	// duplicate content, so a retry after a failed or timed-out write would
	// otherwise fail forever. A matching disabled record is enabled instead.
	existing := outputRecords(current.ResourceRecords)
	changed := current.Ttl != int64(ttl)
	added := make([]resourceRecord, 0, len(values))
	for _, v := range values {
		i := indexOfContent(existing, contentToString(v.Content))
		switch {
		case i < 0:
			added = append(added, v)
			changed = true
		case v.Enabled && !existing[i].Enabled:
			existing[i].Enabled = true
			changed = true
		}
	}
	if !changed {
		return nil
	}
	return c.replace(ctx, zone, recordName, recordType, int64(ttl), current, append(added, existing...))
}

// UpdateRRSet removes the values in remove and adds the values in add with one
// read and one write. The RRset is not deleted and recreated when every value
// is replaced, so its meta and pickers are kept. ttl is applied only when
// values are added; a removal alone keeps the RRset TTL. The RRset is deleted
// when no values remain.
func (c *gcoreClient) UpdateRRSet(ctx context.Context, zone, name, recordType string,
	remove []string, add []resourceRecord, ttl int) error {
	zone, name = strings.Trim(zone, "."), strings.Trim(name, ".")

	current, err := c.zones.Rrsets.Get(ctx, recordType, dns.ZoneRrsetGetParams{ZoneName: zone, RrsetName: name})
	if isNotFound(err) {
		if len(add) == 0 {
			return nil
		}
		return c.create(ctx, zone, name, recordType, add, ttl)
	}
	if err != nil {
		return fmt.Errorf("get rrset %s %s: %w", name, recordType, err)
	}

	changed := false
	kept := make([]resourceRecord, 0, len(current.ResourceRecords))
	for _, r := range outputRecords(current.ResourceRecords) {
		if slices.Contains(remove, contentToString(r.Content)) {
			changed = true
			continue
		}
		kept = append(kept, r)
	}
	newTTL := current.Ttl
	added := make([]resourceRecord, 0, len(add))
	if len(add) > 0 {
		newTTL = int64(ttl)
		changed = changed || newTTL != current.Ttl
	}
	for _, v := range add {
		i := indexOfContent(kept, contentToString(v.Content))
		switch {
		case i < 0:
			added = append(added, v)
			changed = true
		case v.Enabled && !kept[i].Enabled:
			kept[i].Enabled = true
			changed = true
		}
	}
	if !changed {
		return nil
	}

	records := append(added, kept...)
	if len(records) == 0 {
		_, err = c.zones.Rrsets.Delete(ctx, recordType, dns.ZoneRrsetDeleteParams{ZoneName: zone, RrsetName: name})
		if err != nil && !isNotFound(err) {
			return fmt.Errorf("delete rrset %s %s: %w", name, recordType, err)
		}
		return nil
	}
	return c.replace(ctx, zone, name, recordType, newTTL, current, records)
}

// create creates a new RRset with values.
func (c *gcoreClient) create(ctx context.Context, zone, name, recordType string, values []resourceRecord, ttl int) error {
	records := make([]dns.ZoneRrsetNewParamsResourceRecord, 0, len(values))
	for _, v := range values {
		records = append(records, dns.ZoneRrsetNewParamsResourceRecord{
			Content: v.Content,
			Enabled: param.NewOpt(v.Enabled),
			Meta:    v.Meta,
		})
	}
	// No retries: a retried create of an RRset that now exists only returns 409 again.
	_, err := c.zones.Rrsets.New(ctx, recordType, dns.ZoneRrsetNewParams{
		ZoneName:        zone,
		RrsetName:       name,
		ResourceRecords: records,
		Ttl:             param.NewOpt(int64(ttl)),
	}, option.WithMaxRetries(0))
	if err != nil {
		return fmt.Errorf("create rrset %s %s: %w", name, recordType, err)
	}
	return nil
}

func indexOfContent(records []resourceRecord, content string) int {
	for i, r := range records {
		if contentToString(r.Content) == content {
			return i
		}
	}
	return -1
}

// DeleteRRSetRecord removes the records whose content matches one of contents.
// The RRset is deleted when no records remain.
func (c *gcoreClient) DeleteRRSetRecord(ctx context.Context, zone, name, recordType string, contents ...string) error {
	zone, name = strings.Trim(zone, "."), strings.Trim(name, ".")

	current, err := c.zones.Rrsets.Get(ctx, recordType, dns.ZoneRrsetGetParams{ZoneName: zone, RrsetName: name})
	if isNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("get rrset %s %s: %w", name, recordType, err)
	}
	if len(current.ResourceRecords) == 0 {
		return nil
	}

	remaining := make([]resourceRecord, 0, len(current.ResourceRecords))
LOOP:
	for _, r := range outputRecords(current.ResourceRecords) {
		if len(r.Content) == 0 {
			continue
		}
		for _, toDelete := range contents {
			if toDelete == contentToString(r.Content) {
				continue LOOP
			}
		}
		remaining = append(remaining, r)
	}

	if len(remaining) == 0 {
		_, err = c.zones.Rrsets.Delete(ctx, recordType, dns.ZoneRrsetDeleteParams{ZoneName: zone, RrsetName: name})
		if err != nil && !isNotFound(err) {
			return fmt.Errorf("delete rrset %s %s: %w", name, recordType, err)
		}
		return nil
	}
	return c.replace(ctx, zone, name, recordType, current.Ttl, current, remaining)
}

// replace writes records to the RRset and keeps the RRset meta and pickers of
// current: the API clears them when a PUT omits them.
func (c *gcoreClient) replace(ctx context.Context, zone, name, recordType string, ttl int64,
	current *dns.DNSOutputRrset, records []resourceRecord) error {
	params := dns.ZoneRrsetReplaceParams{
		ZoneName:        zone,
		RrsetName:       name,
		ResourceRecords: make([]dns.ZoneRrsetReplaceParamsResourceRecord, 0, len(records)),
		Ttl:             param.NewOpt(ttl),
		Meta:            current.Meta,
	}
	for _, r := range records {
		params.ResourceRecords = append(params.ResourceRecords, dns.ZoneRrsetReplaceParamsResourceRecord{
			Content: r.Content,
			Enabled: param.NewOpt(r.Enabled),
			Meta:    r.Meta,
		})
	}
	for _, p := range current.Pickers {
		picker := dns.ZoneRrsetReplaceParamsPicker{Type: p.Type}
		if p.JSON.Limit.Valid() {
			picker.Limit = param.NewOpt(p.Limit)
		}
		if p.JSON.Strict.Valid() {
			picker.Strict = param.NewOpt(p.Strict)
		}
		params.Pickers = append(params.Pickers, picker)
	}

	if _, err := c.zones.Rrsets.Replace(ctx, recordType, params); err != nil {
		return fmt.Errorf("update rrset %s %s: %w", name, recordType, err)
	}
	return nil
}

func outputRecords(in []dns.DNSOutputRrsetResourceRecord) []resourceRecord {
	out := make([]resourceRecord, 0, len(in))
	for _, r := range in {
		out = append(out, resourceRecord{Content: r.Content, Enabled: r.Enabled, Meta: r.Meta})
	}
	return out
}

func isNotFound(err error) bool {
	var apiErr *dns.Error
	return errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound
}
