package store

import (
	"sort"
	"strconv"
	"strings"
	"time"
)

// Provider kinds.
const (
	ProviderJellyfin  = "jellyfin"  // library, and who may sign in
	ProviderFolder    = "folder"    // video files on this server, for built channels
	ProviderIPTV      = "iptv"      // M3U playlist + XMLTV guide
	ProviderXtream    = "xtream"    // an Xtream Codes IPTV login
	ProviderHDHomeRun = "hdhomerun" // an antenna tuner on the network
	ProviderCalibre   = "calibre"   // OPDS books
	ProviderPinePods  = "pinepods"
	ProviderRadio     = "radio" // a site with a stations.json
)

// Provider is a service Diffuse is connected to. The apps reach it through Diffuse.
type Provider struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
	Name string `json:"name"`
	// URL is the service's address, or the folder's path.
	URL   string `json:"url"`
	Guide string `json:"guide,omitempty"` // iptv: the XMLTV address
	User  string `json:"user,omitempty"`
	// Secret is a token, key or password. It never leaves the server.
	Secret string `json:"secret,omitempty"`
	// UserID is the Jellyfin user the token belongs to.
	UserID string `json:"userId,omitempty"`
	// Include and Exclude filter channels by name or group (regular expressions).
	Include string `json:"include,omitempty"`
	Exclude string `json:"exclude,omitempty"`
	// FirstNumber renumbers the channels from here (0 = as the source numbers them).
	FirstNumber int `json:"firstNumber,omitempty"`
	// Everyone lets every account use it in the apps; otherwise only administrators.
	Everyone bool `json:"everyone"`
	// Quotes indexes what is said in a Jellyfin library.
	Quotes bool `json:"quotes,omitempty"`
	// SyncPackages mirrors the packages set up in Jellyfin's Zedtel plugin.
	SyncPackages bool `json:"syncPackages,omitempty"`

	Items     int       `json:"items"`
	Error     string    `json:"error,omitempty"`
	CheckedAt time.Time `json:"checkedAt,omitzero"`
	CreatedAt time.Time `json:"createdAt"`
}

// Account is a person who signs in by name. The server's own password signs in an administrator
// without an account.
type Account struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Admin may change the server's setup.
	Admin bool `json:"admin"`
	// AllChannels ignores packages (Jellyfin administrators, when the plugin says so).
	AllChannels bool     `json:"allChannels,omitempty"`
	Packages    []string `json:"packages"`
	// PasswordHash is bcrypt, for accounts that don't sign in through Jellyfin.
	PasswordHash string `json:"passwordHash,omitempty"`
	JellyfinID   string `json:"jellyfinId,omitempty"`
	Disabled     bool   `json:"disabled,omitempty"`
	// PlaylistKey opens this account's channels in other players.
	PlaylistKey string    `json:"playlistKey,omitempty"`
	CreatedAt   time.Time `json:"createdAt"`
}

// Package is a set of channel numbers only some accounts have ("200-299, 500-599").
type Package struct {
	Name     string `json:"name"`
	Channels string `json:"channels"`
}

// InRanges reports whether a channel number is in a list like "200-299, 215".
func InRanges(spec, number string) bool {
	// "7.1" (antenna subchannels) belongs with 7.
	n, err := strconv.Atoi(strings.SplitN(strings.TrimSpace(number), ".", 2)[0])
	if err != nil {
		return false
	}
	for _, part := range strings.Split(spec, ",") {
		lo, hi, ranged := strings.Cut(part, "-")
		a, err := strconv.Atoi(strings.TrimSpace(lo))
		if err != nil {
			continue
		}
		b := a
		if ranged {
			if b, err = strconv.Atoi(strings.TrimSpace(hi)); err != nil {
				continue
			}
		}
		if a <= n && n <= b {
			return true
		}
	}
	return false
}

// PackageOf is the package a channel is in ("" = basic, everyone has it). The first match wins.
func PackageOf(packages []Package, c Channel) string {
	for _, p := range packages {
		if InRanges(p.Channels, c.Number) {
			return p.Name
		}
	}
	return ""
}

// Has reports whether an account has a package.
func (a Account) Has(name string) bool {
	if name == "" || a.AllChannels || a.Admin {
		return true
	}
	for _, p := range a.Packages {
		if strings.EqualFold(p, name) {
			return true
		}
	}
	return false
}

// MARK: Stations (channels built from the library)

// Station is a channel Diffuse plays out itself, from the library.
type Station struct {
	ID     string `json:"id"`
	Number string `json:"number"`
	Name   string `json:"name"`
	Group  string `json:"group,omitempty"`
	Logo   string `json:"logo,omitempty"`
	// TimeZone is for the weekly slots (IANA name).
	TimeZone    string       `json:"timeZone,omitempty"`
	Collections []Collection `json:"collections"`
	// Rotation plays in order, over and over, around the slots.
	Rotation []Play `json:"rotation"`
	// Slots air something at a set time every week.
	Slots []Slot `json:"slots,omitempty"`
	// Filler is the collection that fills gaps and breaks ("" = none).
	Filler string `json:"filler,omitempty"`
	// Breaks puts filler inside and between programmes.
	Breaks *Breaks `json:"breaks,omitempty"`
	// Align starts programmes on multiples of this many minutes (0 = back to back).
	Align     int        `json:"align,omitempty"`
	Watermark *Watermark `json:"watermark,omitempty"`
	CreatedAt time.Time  `json:"createdAt"`
	UpdatedAt time.Time  `json:"updatedAt"`
}

// Collection is a search over the library, in an order.
type Collection struct {
	Key   string `json:"key"`
	Query string `json:"query"`
	Order string `json:"order"` // "chronological" or "shuffle"
	// Start is where a chronological one begins the first time: "S15E04", "South Park S15E04" or
	// a title ("" = its first video). After its last video it goes on from the first.
	Start string `json:"start,omitempty"`
}

// Play airs the next Count items of a collection.
type Play struct {
	Collection string `json:"collection"`
	Count      int    `json:"count"`
}

// Slot airs a collection at a time on some weekdays.
type Slot struct {
	Weekdays   []time.Weekday `json:"weekdays"` // 0 = Sunday
	At         string         `json:"at"`       // "HH:MM"
	Collection string         `json:"collection"`
	Count      int            `json:"count"`
}

// Breaks are commercial breaks: at a programme's chapters, and after it.
type Breaks struct {
	Seconds int `json:"seconds"` // at most this long; clips are never cut
	Every   int `json:"every"`   // at least this many minutes apart
}

// Watermark is drawn over programmes, not over filler.
type Watermark struct {
	Image    string  `json:"image"`    // address or path on the server
	Opacity  float64 `json:"opacity"`  // 0-1
	Position string  `json:"position"` // "bottom-right", "bottom-left", "top-right", "top-left"
	Width    int     `json:"width"`    // percent of the picture
}

// StationSource marks a station's channel, and StationURL is its stream address inside Diffuse.
const StationSource = "station"

func StationURL(id string) string { return "station:" + id }

// IsStation reports whether a stream is played out here, so it needs no tuner.
func IsStation(streamURL string) bool { return strings.HasPrefix(streamURL, "station:") }

// MARK: Database

func (s *Store) Providers(kinds ...string) []Provider {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := []Provider{}
	for _, p := range s.data.Providers {
		ok := len(kinds) == 0
		for _, k := range kinds {
			ok = ok || p.Kind == k
		}
		if ok {
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out
}

func (s *Store) Provider(id string) (Provider, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	p, ok := s.data.Providers[id]
	if !ok {
		return Provider{}, ErrNotFound
	}
	return p, nil
}

func (s *Store) PutProvider(p Provider) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data.Providers[p.ID] = p
	return s.saveLocked()
}

// UpdateProvider changes a provider that still exists.
func (s *Store) UpdateProvider(id string, fn func(*Provider)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.data.Providers[id]
	if !ok {
		return ErrNotFound
	}
	fn(&p)
	s.data.Providers[id] = p
	return s.saveLocked()
}

// DeleteProvider removes a provider with its channels and guide.
func (s *Store) DeleteProvider(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.data.Providers[id]; !ok {
		return ErrNotFound
	}
	delete(s.data.Providers, id)
	s.dropSourceLocked(id)
	return s.saveLocked()
}

func (s *Store) dropSourceLocked(source string) {
	for k, c := range s.data.Channels {
		if c.Source == source {
			delete(s.data.Channels, k)
		}
	}
	for k, p := range s.data.Programmes {
		if p.Source == source {
			delete(s.data.Programmes, k)
		}
	}
}

func (s *Store) Accounts() []Account {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := []Account{}
	for _, a := range s.data.Accounts {
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name) })
	return out
}

func (s *Store) Account(id string) (Account, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	a, ok := s.data.Accounts[id]
	if !ok {
		return Account{}, ErrNotFound
	}
	return a, nil
}

func (s *Store) PutAccount(a Account) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data.Accounts[a.ID] = a
	return s.saveLocked()
}

// UpdateAccounts changes all accounts at once (a sync), saving only when fn reports a change.
func (s *Store) UpdateAccounts(fn func(map[string]Account) bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !fn(s.data.Accounts) {
		return nil
	}
	return s.saveLocked()
}

// DeleteAccount removes an account and signs it out everywhere.
func (s *Store) DeleteAccount(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.data.Accounts[id]; !ok {
		return ErrNotFound
	}
	delete(s.data.Accounts, id)
	for t, x := range s.data.Sessions {
		if x.AccountID == id {
			delete(s.data.Sessions, t)
		}
	}
	for t, d := range s.data.Devices {
		if d.Account == id {
			delete(s.data.Devices, t)
		}
	}
	return s.saveLocked()
}

// EndSessions signs an account out everywhere.
func (s *Store) EndSessions(account string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for t, x := range s.data.Sessions {
		if x.AccountID == account {
			delete(s.data.Sessions, t)
		}
	}
	return s.saveLocked()
}

func (s *Store) Packages() []Package {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]Package{}, s.data.Packages...)
}

func (s *Store) SetPackages(p []Package) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data.Packages = p
	return s.saveLocked()
}

func (s *Store) Stations() []Station {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := []Station{}
	for _, x := range s.data.Stations {
		out = append(out, x)
	}
	sort.Slice(out, func(i, j int) bool { return naturalLess(out[i].Number, out[j].Number) })
	return out
}

func (s *Store) Station(id string) (Station, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	x, ok := s.data.Stations[id]
	if !ok {
		return Station{}, ErrNotFound
	}
	return x, nil
}

// PutStation saves a station and the channel people watch it on.
func (s *Store) PutStation(x Station) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data.Stations[x.ID] = x
	s.data.Channels[x.ID] = Channel{ID: x.ID, Number: x.Number, Name: x.Name, Group: x.Group, Logo: x.Logo,
		TVGID: "diffuse." + x.ID, StreamURL: StationURL(x.ID), Source: StationSource}
	return s.saveLocked()
}

func (s *Store) DeleteStation(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.data.Stations[id]; !ok {
		return ErrNotFound
	}
	delete(s.data.Stations, id)
	delete(s.data.Channels, id)
	for k, p := range s.data.Programmes {
		if p.ChannelID == id {
			delete(s.data.Programmes, k)
		}
	}
	return s.saveLocked()
}
