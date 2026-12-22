package memstore

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"hash/maphash"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"sync"
	"time"

	"github.com/nussjustin/httpcache"
	"github.com/nussjustin/httpcache/httpcacheutil"
)

// Options can be used to configure a [Store].
//
// The zero value is a valid configuration and should be good enough for most cases.
type Options struct {
	// HeuristicFreshnessLifetime is the default freshness lifetime used when no max-age/s-maxage Cache-Control
	// directives or Expire are set and is used for checking if a response is expired.
	HeuristicFreshnessLifetime time.Duration

	// Private should be set to true if the cache is considered private.
	//
	// This is used when calculating freshness for expired items. See [Options.ReturnNilForExpiredResponses].
	Private bool

	// ReturnDetailString enables returning details in [MemoryStore.Get] and [Store.Set] for use in the
	// Cache-Status header.
	ReturnDetailString bool

	// ReturnNilForExpiredResponses, if true, causes [Store.Get] to return (nil, nil) once a response is expired
	// for at least ReturnNilForExpiredResponsesAfter.
	ReturnNilForExpiredResponses bool

	// ReturnNilForExpiredResponsesAfter is the duration after which an expired response is no longer returned.
	ReturnNilForExpiredResponsesAfter time.Duration

	// ValidateNoVarySearch, if true, causes [Store.Set] to return an error when the response contains an invalid
	// No-Vary-Search header.
	//
	// By default, the store will ignore an invalid header instead.
	ValidateNoVarySearch bool
}

// Store implements a [github.com/nussjustin/httpcache.Store] that stores all responses in memory.
//
// The store has no limits on the number of stored responses and never removes expired responses, unless explicitly
// requested by calling [Store.Prune].
//
// The zero value is safe for use and is equivalent to calling [New] with a zero [Options].
type Store struct {
	opts Options

	entriesMu sync.RWMutex
	entries   map[string][]*storeEntry
}

var _ httpcache.Store = (*Store)(nil)

// New returns a new [Store] using the given options.
func New(opts Options) *Store {
	return &Store{opts: opts}
}

type storeEntry struct {
	origin             httpcacheutil.Origin
	groups             map[string]struct{}
	req                httpcache.RequestData
	resp               httpcache.ResponseData
	urlVariationConfig httpcache.URLVariationConfig
	vary               httpcache.Vary
}

func (e *storeEntry) age() time.Duration {
	now := time.Now()

	var age httpcache.Opt[time.Duration]
	if date, ok := e.resp.Date(); ok {
		age.Value, age.Valid = now.Sub(date), true
	}

	return httpcache.CalculateAge(
		now,
		e.req.Time,
		age,
		e.resp.Time,
		e.resp.Time)
}

func (e *storeEntry) freshness(
	privateCache bool,
	maxStaleDur time.Duration,
	heuristicFreshnessLifetime time.Duration,
) httpcache.Freshness {
	age := e.age()
	date, _ := http.ParseTime(e.resp.Header.Get("Date"))

	var expires httpcache.Opt[time.Time]
	if expiresValues := e.resp.Header["Expires"]; len(expiresValues) > 0 {
		// From https://www.rfc-editor.org/rfc/rfc9111#name-calculating-freshness-lifet
		//
		// When there is more than one value present for a given directive (e.g., two Expires header field lines or
		// multiple Cache-Control: max-age directives), either the first occurrence should be used or the response
		// should be considered stale.
		parsed, err := httpcache.ParseExpires(expiresValues[0])
		if err != nil {
			// From https://www.rfc-editor.org/info/rfc9111/#section-5.3
			//
			// A cache recipient MUST interpret invalid date formats, especially the value "0", as representing a time
			// in the past (i.e., "already expired").
			parsed = time.Time{}
		}
		expires.Value, expires.Valid = parsed, true
	}

	respDirectives, _ := httpcache.ParseResponseDirectives(e.resp.Header.Get("Cache-Control"))

	freshnessLifetime, _ := httpcache.CalculateFreshnessLifetime(
		privateCache,
		date,
		expires,
		respDirectives.MaxAge,
		respDirectives.SMaxAge,
		httpcache.Opt[time.Duration]{
			Value: heuristicFreshnessLifetime,
			Valid: heuristicFreshnessLifetime > 0,
		},
	)

	var minFresh, maxAge, maxStale httpcache.Opt[time.Duration]

	maxAge.Value, maxAge.Valid = freshnessLifetime, true
	maxStale.Value, maxStale.Valid = maxStaleDur-1, maxStaleDur-1 > 0

	return httpcache.CalculateFreshness(
		age,
		freshnessLifetime,
		minFresh,
		maxAge,
		maxStale)
}

var seed = maphash.MakeSeed()

func (m *Store) detail(s string) string {
	if m.opts.ReturnDetailString {
		return s
	}
	return ""
}

func (m *Store) key(req *httpcache.RequestData) string {
	var h maphash.Hash
	h.SetSeed(seed)

	if _, err := httpcacheutil.HashRequest(&h, req.Method, *req.URL, req.Body); err != nil {
		panic(fmt.Errorf("HashRequest returned an error: %w", err))
	}

	var b1 [8]byte
	binary.BigEndian.PutUint64(b1[:], h.Sum64())

	var b2 [8 * 2]byte
	hex.Encode(b2[:], b1[:])

	return string(b2[:])
}

// Clear clears the store, removing all stored responses.
func (m *Store) Clear() {
	m.entriesMu.Lock()
	defer m.entriesMu.Unlock()

	clear(m.entries)
}

// Get implements the [github.com/nussjustin/httpcache.Store.Get] method.
func (m *Store) Get(_ context.Context, req *httpcache.RequestData) (resp *httpcache.ResponseData, detail string, err error) {
	key := m.key(req)

	m.entriesMu.RLock()
	defer m.entriesMu.RUnlock()

	entries := m.entries[key]

	for _, entry := range entries {
		if !entry.urlVariationConfig.Equals(entry.req.URL, req.URL) {
			continue
		}

		if !entry.vary.Equals(entry.req.Header, req.Header) {
			continue
		}

		if m.opts.ReturnNilForExpiredResponses {
			freshness := entry.freshness(
				m.opts.Private,
				m.opts.ReturnNilForExpiredResponsesAfter,
				m.opts.HeuristicFreshnessLifetime,
			)

			if freshness == httpcache.FreshnessExpired {
				return nil, m.detail("expired"), nil
			}
		}

		return &entry.resp, "", nil
	}

	return nil, "", nil
}

// Invalidate implements the [github.com/nussjustin/httpcache.Store.Invalidate] method.
func (m *Store) Invalidate(_ context.Context, origin httpcacheutil.Origin, urls ...url.URL) error {
	m.entriesMu.Lock()
	defer m.entriesMu.Unlock()

	for _, url_ := range urls {
		m.invalidateOneLocked(origin, url_)
	}

	return nil
}

func (m *Store) invalidateOneLocked(origin httpcacheutil.Origin, url_ url.URL) {
	escapedPath := url_.EscapedPath()

	for key, entries := range m.entries {
		m.entries[key] = slices.DeleteFunc(entries, func(entry *storeEntry) bool {
			if !origin.Same(entry.origin) {
				return false
			}

			if entry.req.URL.EscapedPath() != escapedPath {
				return false
			}

			return true
		})
	}

	maps.DeleteFunc(m.entries, func(_ string, entries []*storeEntry) bool {
		return len(entries) == 0
	})
}

// InvalidateGroups implements the [github.com/nussjustin/httpcache.Store.InvalidateGroups] method.
func (m *Store) InvalidateGroups(_ context.Context, origin httpcacheutil.Origin, groups ...string) error {
	m.entriesMu.Lock()
	defer m.entriesMu.Unlock()

	for _, group := range groups {
		m.invalidateOneGroupLocked(origin, group)
	}

	return nil
}

func (m *Store) invalidateOneGroupLocked(origin httpcacheutil.Origin, group string) {
	for key, entries := range m.entries {
		m.entries[key] = slices.DeleteFunc(entries, func(entry *storeEntry) bool {
			_, ok := entry.groups[group]
			return ok && origin.Same(entry.origin)
		})
	}

	maps.DeleteFunc(m.entries, func(_ string, entries []*storeEntry) bool {
		return len(entries) == 0
	})
}

// Prune removes all expired responses from the store.
func (m *Store) Prune() {
	m.entriesMu.Lock()
	defer m.entriesMu.Unlock()

	for key, entries := range m.entries {
		m.entries[key] = slices.DeleteFunc(entries, func(entry *storeEntry) bool {
			freshness := entry.freshness(m.opts.Private, 0, m.opts.HeuristicFreshnessLifetime)

			return freshness == httpcache.FreshnessExpired
		})
	}

	maps.DeleteFunc(m.entries, func(_ string, entries []*storeEntry) bool {
		return len(entries) == 0
	})
}

// Set implements the [github.com/nussjustin/httpcache.Store.Set] method.
func (m *Store) Set(_ context.Context, req *httpcache.RequestData, resp *httpcache.ResponseData) (detail string, err error) {
	vary := httpcache.ParseVary(resp.Header["Vary"])

	if vary.Wildcard() {
		return m.detail("Vary wildcard"), nil
	}

	urlVariationConfig, err := httpcache.ParseNoVarySearch(resp.Header.Values("No-Vary-Search"))
	if err != nil && m.opts.ValidateNoVarySearch {
		return m.detail("invalid No-Vary-Search"), err
	}

	groups, _ := resp.CacheGroups()

	var groupsMap map[string]struct{}

	if len(groups) > 0 {
		groupsMap = make(map[string]struct{}, len(groups))
		for _, group := range groups {
			groupsMap[group] = struct{}{}
		}
	}

	key := m.key(req)

	origin, _ := httpcacheutil.OriginFromURL(*req.URL)

	entry := &storeEntry{
		origin:             origin,
		groups:             groupsMap,
		req:                *req.Clone(),
		resp:               *resp.Clone(),
		urlVariationConfig: urlVariationConfig,
		vary:               vary,
	}

	m.entriesMu.Lock()
	defer m.entriesMu.Unlock()

	entries := m.entries[key]

	for i := range entries {
		if vary.Equals(entries[i].req.Header, entry.req.Header) {
			entries[i] = entry
			return "", nil
		}
	}

	if m.entries == nil {
		m.entries = make(map[string][]*storeEntry)
	}

	m.entries[key] = append(entries, entry)

	return "", nil
}
