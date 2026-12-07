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
	// zonesConcurrency bounds the parallel zone detail requests of one listing.
	zonesConcurrency = 10
)

// writeOnce turns off the gcore-go retries for RRset writes; reads keep them.
// A write can fail on the client while the API still applies it (a slow
// write on a large zone, a gateway error): a retry then sends the same large
// write again or gets 409 for a create. external-dns runs the whole plan again
// on its next loop, and the next run reads the RRset first.
var writeOnce = option.WithMaxRetries(0)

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

type dnsManager interface {
	ZoneNames(ctx context.Context, nameFilters []string) ([]string, error)
	AllZonesWithRecords(ctx context.Context, nameFilters []string) ([]zone, error)
	UpdateRRSet(ctx context.Context, zone, name, recordType string, remove, add []string, ttl int) error
}

// gcoreClient implements dnsManager on top of the gcore-go DNS service. It adds
// the read-modify-write of an RRset, which gcore-go does not provide: gcore-go
// maps one method to one API request.
type gcoreClient struct {
	zones *dns.ZoneService
}

func newGcoreClient(opts ...option.RequestOption) *gcoreClient {
	zones := dns.NewZoneService(opts...)
	return &gcoreClient{zones: &zones}
}

// ZoneNames lists the names of zones matching nameFilters (all zones when nil).
func (c *gcoreClient) ZoneNames(ctx context.Context, nameFilters []string) ([]string, error) {
	var names []string
	pager := c.zones.ListAutoPaging(ctx, dns.ZoneListParams{
		Name:  nameFilters,
		Limit: param.NewOpt[int64](zonesPageLimit),
	})
	for pager.Next() {
		names = append(names, pager.Current().Name)
	}
	if err := pager.Err(); err != nil {
		return nil, fmt.Errorf("list zones: %w", err)
	}
	return names, nil
}

// AllZonesWithRecords lists zones matching nameFilters (all zones when nil) and
// fetches the records of each zone.
func (c *gcoreClient) AllZonesWithRecords(ctx context.Context, nameFilters []string) ([]zone, error) {
	names, err := c.ZoneNames(ctx, nameFilters)
	if err != nil {
		return nil, err
	}

	zones := make([]zone, len(names))
	gr, grCtx := errgroup.WithContext(ctx)
	gr.SetLimit(zonesConcurrency)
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

// UpdateRRSet removes the values in remove and adds the values in add (both
// flat external-dns values) with one read and at most one write:
//   - a missing RRset is created when there is something to add;
//   - an RRset left without values is deleted;
//   - otherwise the RRset is replaced, keeping its meta, its pickers and the
//     enabled state and meta of the records that stay;
//   - nothing is written when nothing changes.
//
// A value already in the RRset is not added again: the API rejects an RRset
// with duplicate content, so a retry after a failed or timed-out write would
// otherwise fail forever. A matching disabled record is enabled instead.
// ttl is applied only when values are added; otherwise the RRset keeps its TTL.
func (c *gcoreClient) UpdateRRSet(ctx context.Context, zone, name, recordType string,
	remove, add []string, ttl int) error {
	if len(remove) == 0 && len(add) == 0 {
		return nil
	}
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

	newTTL := current.Ttl
	if len(add) > 0 {
		newTTL = int64(ttl)
	}
	changed := newTTL != current.Ttl

	kept := make([]dns.ZoneRrsetReplaceParamsResourceRecord, 0, len(current.ResourceRecords))
	index := make(map[string]int, len(current.ResourceRecords)+len(add)) // content -> index in kept, -1 if added
	for _, r := range current.ResourceRecords {
		content := contentToString(r.Content)
		if slices.Contains(remove, content) {
			changed = true
			continue
		}
		index[content] = len(kept)
		kept = append(kept, dns.ZoneRrsetReplaceParamsResourceRecord{
			Content: r.Content,
			Enabled: param.NewOpt(r.Enabled),
			Meta:    r.Meta,
		})
	}
	var added []dns.ZoneRrsetReplaceParamsResourceRecord
	for _, v := range add {
		content := contentFromValue(recordType, v)
		key := contentToString(content)
		i, ok := index[key]
		switch {
		case !ok:
			index[key] = -1
			added = append(added, dns.ZoneRrsetReplaceParamsResourceRecord{
				Content: content,
				Enabled: param.NewOpt(true),
			})
			changed = true
		case i >= 0 && !kept[i].Enabled.Value:
			kept[i].Enabled = param.NewOpt(true)
			changed = true
		}
	}
	if !changed {
		return nil
	}

	records := append(added, kept...)
	if len(records) == 0 {
		_, err = c.zones.Rrsets.Delete(ctx, recordType, dns.ZoneRrsetDeleteParams{ZoneName: zone, RrsetName: name}, writeOnce)
		if err != nil && !isNotFound(err) {
			return fmt.Errorf("delete rrset %s %s: %w", name, recordType, err)
		}
		return nil
	}
	return c.replace(ctx, zone, name, recordType, newTTL, current, records)
}

// create creates a new RRset with values.
func (c *gcoreClient) create(ctx context.Context, zone, name, recordType string, values []string, ttl int) error {
	records := make([]dns.ZoneRrsetNewParamsResourceRecord, 0, len(values))
	for _, v := range values {
		records = append(records, dns.ZoneRrsetNewParamsResourceRecord{
			Content: contentFromValue(recordType, v),
			Enabled: param.NewOpt(true),
		})
	}
	_, err := c.zones.Rrsets.New(ctx, recordType, dns.ZoneRrsetNewParams{
		ZoneName:        zone,
		RrsetName:       name,
		ResourceRecords: records,
		Ttl:             param.NewOpt(int64(ttl)),
	}, writeOnce)
	if err != nil {
		return fmt.Errorf("create rrset %s %s: %w", name, recordType, err)
	}
	return nil
}

// replace writes records to the RRset and keeps the RRset meta and pickers of
// current: the API clears them when a PUT omits them.
func (c *gcoreClient) replace(ctx context.Context, zone, name, recordType string, ttl int64,
	current *dns.DNSOutputRrset, records []dns.ZoneRrsetReplaceParamsResourceRecord) error {
	params := dns.ZoneRrsetReplaceParams{
		ZoneName:        zone,
		RrsetName:       name,
		ResourceRecords: records,
		Ttl:             param.NewOpt(ttl),
		Meta:            current.Meta,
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

	if _, err := c.zones.Rrsets.Replace(ctx, recordType, params, writeOnce); err != nil {
		return fmt.Errorf("update rrset %s %s: %w", name, recordType, err)
	}
	return nil
}

func isNotFound(err error) bool {
	var apiErr *dns.Error
	return errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound
}
