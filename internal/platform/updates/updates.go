//go:build !nsgo_noupdates

// Package updates finds a newer version of the app for the backends whose
// platforms have no updater of their own (updater.Check): in the app's
// appcast, the RSS feed in Sparkle's format that nsgo build writes, on
// Linux and Android, and in the App Store on iOS. macOS and Windows hand
// the same appcast to Sparkle and WinSparkle instead.
package updates

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/nsgo-dev/nsgo/internal/driver"
	"github.com/nsgo-dev/nsgo/internal/platform/imageload"
)

// build is the version an appcast's items are compared with.
func (c Config) build() string {
	if c.Build != "" {
		return c.Build
	}
	return c.Version
}

// timeout bounds one check.
const timeout = 30 * time.Second

// Answer runs find off the main thread and dispatches what it found as
// the EventUpdate answering request id.
func Answer(id uint32, find func(context.Context) driver.Update, dispatch func(driver.Event)) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		u := find(ctx)
		dispatch(driver.Event{Kind: driver.EventUpdate, Count: id, Data: &u})
	}()
}

// ChannelFeed is release channel name's appcast beside feed, for an updater that reads no sparkle:channel and so a feed of each channel's own (WinSparkle): appcast-windows_x64.xml's beta channel is appcast-windows_x64-beta.xml. The default stream, "", reads feed itself.
func ChannelFeed(feed, name string) string {
	u, err := url.Parse(feed)
	if name == "" || err != nil {
		return feed
	}
	u.Path = strings.TrimSuffix(u.Path, ".xml") + "-" + name + ".xml"
	u.RawPath = ""
	return u.String()
}

// Find reads c's appcast and answers with the newest item r allows when that is newer than the running build.
func Find(ctx context.Context, c Config, r driver.UpdateRequest) driver.Update {
	return FindMatching(ctx, c, r, nil)
}

// FindMatching reads c's appcast and answers with the newest release r allows (ParseAppcastItems) when that is newer than the running build; an appcast none of whose releases r allows, such as one whose only release is on another channel or still rolling out to other groups, has none newer, as Sparkle answers. Among items of that build, it selects the first signed item match accepts (or the first signed item when match is nil) as the downloadable package; when none matches or the appcast is unsigned, Download is left empty so the updater offers the release's page.
func FindMatching(ctx context.Context, c Config, r driver.UpdateRequest, match func(Item) bool) driver.Update {
	u := c.answer(false)
	if !c.Checks(false) {
		return u
	}
	body, err := get(ctx, c.Feed)
	if err == nil {
		var items []Item
		if items, err = ParseAppcastItems(body, r, time.Now()); err == nil && len(items) > 0 && Newer(items[0].Build, c.build()) {
			chosen := items[0]
			u.Version, u.URL, u.Notes = chosen.Version, chosen.Link, chosen.Notes
			// Only a package signed with the app's key is installed; an unsigned appcast, which a release built without NSGO_UPDATES_KEY writes, offers the release's page instead.
			if c.Key != "" && !c.PageOnly {
				for _, item := range items {
					if item.Signature == "" || item.Download == "" {
						continue
					}
					if match == nil || match(item) {
						u.Version, u.URL, u.Notes = item.Version, item.Link, item.Notes
						u.Download, u.Signature, u.SHA256, u.Key, u.Size = item.Download, item.Signature, item.SHA256, c.Key, item.Size
						break
					}
				}
			}
		}
	}
	if err != nil {
		u.Err = err.Error()
	}
	return u
}

// FindInAppStore asks the App Store of country, an ISO 3166 code or ""
// for the United States', for the app by its bundle ID, and answers with
// its version there when that is newer than the running one. An app the
// store does not list there has none newer.
func FindInAppStore(ctx context.Context, c Config, country string) driver.Update {
	return findInAppStore(ctx, c, country, "")
}

// FindInMacAppStore asks Apple's lookup API for a Mac app, whose entity
// differs from the iPhone and iPad software returned by the default lookup.
func FindInMacAppStore(ctx context.Context, c Config, country string) driver.Update {
	update := findInAppStore(ctx, c, country, "desktopSoftware")
	if page, err := url.Parse(update.URL); err == nil && (page.Hostname() == "apps.apple.com" || page.Hostname() == "itunes.apple.com") {
		page.Scheme = "macappstore"
		update.URL = page.String()
	}
	return update
}

func findInAppStore(ctx context.Context, c Config, country, entity string) driver.Update {
	u := c.answer(true)
	if !c.Checks(true) {
		return u
	}
	if c.ID == "" {
		u.Err = "updates: the app has no bundle ID"
		return u
	}
	q := url.Values{"bundleId": {c.ID}}
	if entity != "" {
		q.Set("entity", entity)
	}
	if country != "" {
		q.Set("country", strings.ToLower(country))
	}
	body, err := get(ctx, "https://itunes.apple.com/lookup?"+q.Encode())
	if err != nil {
		u.Err = err.Error()
		return u
	}
	version, link, err := parseLookup(body)
	if err != nil {
		u.Err = err.Error()
	} else if version != "" && Newer(version, c.Version) {
		u.Version, u.URL = version, link
	}
	return u
}

// parseLookup reads the App Store's lookup answer: the first result's
// version and page, none when it lists no app.
func parseLookup(body []byte) (version, link string, err error) {
	var r struct {
		Results []struct {
			Version string `json:"version"`
			URL     string `json:"trackViewUrl"`
			ID      int64  `json:"trackId"`
		} `json:"results"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return "", "", fmt.Errorf("updates: the App Store's answer: %w", err)
	}
	if len(r.Results) == 0 {
		return "", "", nil
	}
	app := r.Results[0]
	// The page the answer names, else the app's by its ID in the store.
	link = webURL(app.URL)
	if link == "" && app.ID > 0 {
		link = fmt.Sprintf("https://apps.apple.com/app/id%d", app.ID)
	}
	return strings.TrimSpace(app.Version), link, nil
}

// get downloads rawURL with the backend's HTTP client, enforcing HTTPS and
// rejecting redirects that downgrade from HTTPS to HTTP.
func get(ctx context.Context, rawURL string) ([]byte, error) {
	if imageload.HTTPNoRedirect == nil && imageload.HTTP == nil {
		return nil, errors.New("updates: no HTTP client")
	}
	start, err := imageload.ParseHTTPSURL(rawURL, false)
	if err != nil {
		return nil, fmt.Errorf("updates: %w", err)
	}
	headers := imageload.Header{"Cache-Control": {"no-cache"}}
	resp, finalURL, err := imageload.FollowHTTPSRedirects(ctx, start, func(ctx context.Context, cur *url.URL) (*imageload.Response, error) {
		if imageload.HTTPNoRedirect != nil {
			return imageload.HTTPNoRedirect(ctx, cur.String(), headers, func(int64, int64) {})
		}
		return imageload.HTTP(ctx, cur.String(), headers, func(int64, int64) {})
	})
	if err != nil {
		return nil, fmt.Errorf("updates: %w", err)
	}
	if resp.Status != 200 {
		return nil, fmt.Errorf("updates: %s answered %d", finalURL.String(), resp.Status)
	}
	return resp.Body, nil
}

// Item is a release an appcast lists.
type Item struct {
	// Version is what users see (sparkle:shortVersionString, else
	// sparkle:version) and Build what is compared (sparkle:version).
	Version, Build string
	// Link is the release's page, else its download.
	Link string
	// Notes are the release's notes as plain text, "" without any.
	Notes string
	// Download and its integrity metadata name the package itself.
	Download, Signature, SHA256 string
	Size                        int64
}

// appcast is the part of Sparkle's feed the backends read. An item's
// versions are elements of their own, or the enclosure's attributes in
// Sparkle's older form.
type appcast struct {
	Items []struct {
		Link         string `xml:"link"`
		Description  string `xml:"description"`
		PubDate      string `xml:"pubDate"`
		Version      string `xml:"http://www.andymatuschak.org/xml-namespaces/sparkle version"`
		ShortVersion string `xml:"http://www.andymatuschak.org/xml-namespaces/sparkle shortVersionString"`
		Channel      string `xml:"http://www.andymatuschak.org/xml-namespaces/sparkle channel"`
		Rollout      string `xml:"http://www.andymatuschak.org/xml-namespaces/sparkle phasedRolloutInterval"`
		Enclosure    struct {
			URL          string `xml:"url,attr"`
			Length       int64  `xml:"length,attr"`
			Signature    string `xml:"http://www.andymatuschak.org/xml-namespaces/sparkle edSignature,attr"`
			SHA256       string `xml:"http://www.andymatuschak.org/xml-namespaces/sparkle sha256,attr"`
			Version      string `xml:"http://www.andymatuschak.org/xml-namespaces/sparkle version,attr"`
			ShortVersion string `xml:"http://www.andymatuschak.org/xml-namespaces/sparkle shortVersionString,attr"`
		} `xml:"enclosure"`
	} `xml:"channel>item"`
}

// ParseAppcast reads an appcast's newest release on the default stream: its first item of the highest build that names one and a page or download.
func ParseAppcast(data []byte) (Item, error) {
	items, err := ParseAppcastItems(data, driver.UpdateRequest{}, time.Time{})
	if err != nil {
		return Item{}, err
	}
	if len(items) == 0 {
		return Item{}, errors.New("updates: the appcast lists no release on the default stream")
	}
	return items[0], nil
}

// RolloutGroups is how many groups phased rollouts split installations into, as Sparkle's: an installation's group is its rollout ID modulo RolloutGroups.
const RolloutGroups = 7

// ParseAppcastItems reads all items of the newest release r allows at now: every item of the highest build that names a build and a page or download, in feed order. Linux appcasts list one item per package format for the same build. As Sparkle does, an item whose sparkle:channel is not r's is skipped, and, for a phased check, so is one whose sparkle:phasedRolloutInterval has not reached r's group: group g takes it g intervals after its pubDate. It returns no items and no error when it skipped every release for r, and an error when the appcast lists none at all.
func ParseAppcastItems(data []byte, r driver.UpdateRequest, now time.Time) ([]Item, error) {
	var feed appcast
	if err := xml.Unmarshal(data, &feed); err != nil {
		return nil, fmt.Errorf("updates: the appcast: %w", err)
	}
	var newest []Item
	withheld := false
	for _, it := range feed.Items {
		item := Item{
			Build:    first(it.Version, it.Enclosure.Version),
			Download: webURL(it.Enclosure.URL), Signature: strings.TrimSpace(it.Enclosure.Signature),
			SHA256: strings.TrimSpace(it.Enclosure.SHA256), Size: it.Enclosure.Length,
		}
		item.Version = first(it.ShortVersion, it.Enclosure.ShortVersion, item.Build)
		item.Link = first(webURL(it.Link), webURL(it.Enclosure.URL))
		item.Notes = NotesText(it.Description)
		if item.Build == "" || item.Link == "" {
			continue
		}
		if channel := strings.TrimSpace(it.Channel); channel != "" && channel != r.Channel {
			withheld = true
			continue
		}
		if r.Phased && !rolledOut(it.PubDate, it.Rollout, r.RolloutID, now) {
			withheld = true
			continue
		}
		if len(newest) == 0 || Newer(item.Build, newest[0].Build) {
			newest = []Item{item}
		} else if compare(item.Build, newest[0].Build) == 0 {
			newest = append(newest, item)
		}
	}
	if len(newest) == 0 && !withheld {
		return nil, errors.New("updates: the appcast lists no release")
	}
	return newest, nil
}

// rolledOut reports whether a phased rollout released on date, an RFC 822 time, every interval seconds a group, has reached the group of the installation id identifies by now. An item without a valid interval or date is released to every group, as Sparkle's.
func rolledOut(date, interval string, id uint32, now time.Time) bool {
	seconds, err := strconv.ParseInt(strings.TrimSpace(interval), 10, 64)
	if err != nil || seconds <= 0 {
		return true
	}
	released, ok := pubDate(date)
	if !ok {
		return true
	}
	return now.Sub(released).Seconds() >= float64(id%RolloutGroups)*float64(seconds)
}

// pubDateLayouts are the RFC 822 forms an appcast's pubDate takes, nsgo build's first. net/mail would parse them too, but it links package net into every app with an updater.
var pubDateLayouts = []string{time.RFC1123Z, time.RFC1123, "Mon, 2 Jan 2006 15:04:05 -0700", "Mon, 2 Jan 2006 15:04:05 MST", "2 Jan 2006 15:04:05 -0700", "2 Jan 2006 15:04:05 MST"}

// pubDate reads an appcast item's pubDate.
func pubDate(date string) (time.Time, bool) {
	date = strings.TrimSpace(date)
	for _, layout := range pubDateLayouts {
		if t, err := time.Parse(layout, date); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// webURL returns link as a browser or a store opens it when it is an https
// URL with a host, else "".
func webURL(link string) string {
	u, err := imageload.ParseHTTPSURL(strings.TrimSpace(link), false)
	if err != nil {
		return ""
	}
	return u.String()
}

// first returns the first of values that is not blank, trimmed.
func first(values ...string) string {
	for _, v := range values {
		if v = strings.TrimSpace(v); v != "" {
			return v
		}
	}
	return ""
}

// Newer reports whether version a is newer than b, as Sparkle compares
// them: run by run, of digits, compared as numbers, of periods and of
// anything else, compared as text. A number is newer than text and a
// period. Where one version has more runs, the next one makes it older
// when it is text (1.0b1 before 1.0) and newer otherwise (1.0.1 after
// 1.0).
func Newer(a, b string) bool { return compare(a, b) > 0 }

// compare orders versions a and b: -1, 0 or 1.
func compare(a, b string) int {
	ra, rb := runs(a), runs(b)
	for i := 0; i < len(ra) && i < len(rb); i++ {
		x, y := ra[i], rb[i]
		if x.kind == y.kind {
			c := strings.Compare(x.text, y.text)
			if x.kind == runNumber {
				c = compareNumbers(x.text, y.text)
			}
			if c != 0 {
				return c
			}
			continue
		}
		switch {
		case y.kind == runText:
			return 1
		case x.kind == runText:
			return -1
		case x.kind == runNumber:
			return 1
		default:
			return -1
		}
	}
	switch {
	case len(ra) > len(rb):
		if ra[len(rb)].kind == runText {
			return -1
		}
		return 1
	case len(rb) > len(ra):
		if rb[len(ra)].kind == runText {
			return 1
		}
		return -1
	}
	return 0
}

// compareNumbers orders runs of digits by their values, however long.
func compareNumbers(a, b string) int {
	a, b = strings.TrimLeft(a, "0"), strings.TrimLeft(b, "0")
	if len(a) != len(b) {
		if len(a) > len(b) {
			return 1
		}
		return -1
	}
	return strings.Compare(a, b)
}

type runKind uint8

const (
	runNumber runKind = iota
	runPeriod
	runText
)

type run struct {
	kind runKind
	text string
}

// runs splits a version into its runs; spaces separate them and are
// dropped.
func runs(v string) []run {
	var out []run
	kindOf := func(r rune) (runKind, bool) {
		switch {
		case r >= '0' && r <= '9':
			return runNumber, true
		case r == '.':
			return runPeriod, true
		case r == ' ' || r == '\t' || r == '\n' || r == '\r':
			return 0, false
		}
		return runText, true
	}
	start, last, open := 0, runKind(0), false
	for i, r := range v {
		k, ok := kindOf(r)
		// Each period is a run of its own, as Sparkle's.
		if open && (!ok || k != last || k == runPeriod) {
			out = append(out, run{last, v[start:i]})
			open = false
		}
		if ok && !open {
			start, last, open = i, k, true
		}
	}
	if open {
		out = append(out, run{last, v[start:]})
	}
	return out
}
