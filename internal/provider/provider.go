// Package provider connects Diffuse to other services (Jellyfin, IPTV, tuners, books, podcasts,
// radio, folders), keeps their channels, guides and libraries current, and passes the apps'
// requests on to them without handing out their credentials.
package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Zedtel-Software/diffuse/internal/library"
	"github.com/Zedtel-Software/diffuse/internal/m3u"
	"github.com/Zedtel-Software/diffuse/internal/store"
	"github.com/Zedtel-Software/diffuse/internal/xmltv"
)

const (
	refreshEvery = 6 * time.Hour
	retryAfter   = 15 * time.Minute
	syncEvery    = 5 * time.Minute // accounts and packages
)

// ErrSignIn means the service refused the name or password.
var ErrSignIn = errors.New("the service refused that name or password")

// Hub keeps the providers.
type Hub struct {
	Store   *store.Store
	Library *library.Library
	FFprobe string
	Client  *http.Client
	Log     *slog.Logger
	Version string
	// LibraryChanged is told when there may be something new to play.
	LibraryChanged func()

	mu   sync.Mutex
	busy map[string]bool
}

// IsLibrary reports whether a kind has videos for built channels.
func IsLibrary(kind string) bool {
	return kind == store.ProviderFolder || kind == store.ProviderJellyfin
}

// Kinds is what the admin offers, in order.
var Kinds = []struct {
	Kind     string `json:"kind"`
	Name     string `json:"name"`
	About    string `json:"about"`
	Address  string `json:"address"` // example
	Guide    bool   `json:"guide"`
	SignIn   string `json:"signIn"` // "", "password" (name and password), "optional" or "key"
	Channels bool   `json:"channels"`
}{
	{store.ProviderJellyfin, "Jellyfin", "Films, shows and music in the apps, videos for built channels, and sign-in for your people with their own accounts.", "http://192.168.1.20:8096", false, "password", false},
	{store.ProviderIPTV, "IPTV playlist", "An M3U playlist and its XMLTV guide.", "https://provider.example/playlist.m3u", true, "", true},
	{store.ProviderXtream, "Xtream Codes", "An IPTV subscription that gives you a server, a user name and a password.", "http://provider.example:8080", false, "password", true},
	{store.ProviderHDHomeRun, "HDHomeRun", "An antenna or cable tuner on your network.", "http://192.168.1.30", true, "", true},
	{store.ProviderFolder, "Folder", "Video files on this server, for the channels you build. Folder names become tags.", "/media/commercials", false, "", false},
	{store.ProviderCalibre, "Calibre", "Books, from a Calibre content server or Calibre-Web (OPDS).", "http://192.168.1.20:8080/opds", false, "optional", false},
	{store.ProviderPinePods, "PinePods", "Podcast subscriptions and positions.", "https://pods.example.com", false, "key", false},
	{store.ProviderRadio, "Radio stations", "A site that lists its stations in stations.json.", "https://radio.example.com", false, "", false},
}

// Connect checks a new or changed provider and signs in. secret is a password or key ("" keeps
// the one it has).
func (h *Hub) Connect(ctx context.Context, p *store.Provider, secret string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	p.Name, p.URL, p.Guide, p.User = strings.TrimSpace(p.Name), strings.TrimSpace(p.URL), strings.TrimSpace(p.Guide), strings.TrimSpace(p.User)
	known := false
	for _, k := range Kinds {
		if k.Kind == p.Kind {
			known = true
			if p.Name == "" {
				p.Name = k.Name
			}
		}
	}
	if !known {
		return fmt.Errorf("unknown kind of provider %q", p.Kind)
	}
	for _, re := range []string{p.Include, p.Exclude} {
		if _, err := regexp.Compile("(?i)" + re); err != nil {
			return fmt.Errorf("the channel filter isn't valid: %w", err)
		}
	}
	if p.Kind == store.ProviderFolder {
		info, err := os.Stat(p.URL)
		if err != nil || !info.IsDir() || !filepath.IsAbs(p.URL) {
			return fmt.Errorf("there is no folder %s on this server (in Docker, mount it into the container)", p.URL)
		}
		p.URL = filepath.Clean(p.URL)
		return nil
	}
	if !strings.Contains(p.URL, "://") {
		p.URL = "http://" + p.URL
	}
	u, err := url.Parse(p.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return errors.New("enter its address, like http://192.168.1.20:8096")
	}
	if p.Kind != store.ProviderIPTV {
		p.URL = strings.TrimRight(p.URL, "/")
	}
	if p.Guide != "" && !strings.HasPrefix(p.Guide, "http://") && !strings.HasPrefix(p.Guide, "https://") {
		return errors.New("the guide needs an http or https address")
	}
	if secret == "" && p.Kind != store.ProviderJellyfin {
		secret = p.Secret
	}

	switch p.Kind {
	case store.ProviderJellyfin:
		if secret == "" {
			if p.Secret == "" {
				return errors.New("enter the user name and password of a Jellyfin account")
			}
			_, err := h.jellyfin(ctx, *p, p.Secret, "/System/Info/Public")
			return err
		}
		login, err := h.jellyfinLogin(ctx, *p, p.User, secret)
		if err != nil {
			return err
		}
		p.Secret, p.UserID, p.User = login.Token, login.ID, login.Name
		return nil
	case store.ProviderPinePods:
		if secret == "" {
			return errors.New("enter an API key (PinePods › Settings › API Keys)")
		}
		p.Secret = secret
		_, err := h.fetch(ctx, p.URL+"/api/data/get_user", http.Header{"Api-Key": {secret}})
		return err
	case store.ProviderCalibre:
		p.Secret = secret
		_, err := h.calibre(ctx, *p, p.URL)
		return err
	case store.ProviderXtream:
		if p.User == "" || secret == "" {
			return errors.New("enter the user name and password of the subscription")
		}
		p.Secret = secret
		raw, err := h.fetch(ctx, h.xtream(*p, "/player_api.php", nil), nil)
		if err != nil {
			return hideAddress(err)
		}
		var info struct {
			User struct {
				Auth json.Number `json:"auth"`
			} `json:"user_info"`
		}
		if json.Unmarshal(raw, &info) != nil || info.User.Auth.String() != "1" {
			return ErrSignIn
		}
		return nil
	case store.ProviderIPTV, store.ProviderHDHomeRun:
		_, err := h.channels(ctx, *p)
		return err
	case store.ProviderRadio:
		_, err := h.fetch(ctx, p.URL+"/stations.json", nil)
		return err
	}
	return nil
}

// hideAddress drops the URL Go puts in its errors: it may hold a sign-in.
func hideAddress(err error) error {
	var u *url.Error
	if errors.As(err, &u) {
		return u.Err
	}
	return err
}

func (h *Hub) fetch(ctx context.Context, address string, header http.Header) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, errors.New("that address isn't valid")
	}
	for k, v := range header {
		req.Header[k] = v
	}
	req.Header.Set("User-Agent", "Diffuse/1.0")
	return h.do(req)
}

func (h *Hub) do(req *http.Request) ([]byte, error) {
	resp, err := h.Client.Do(req)
	if err != nil {
		return nil, hideAddress(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, ErrSignIn
	}
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("it answered %s", resp.Status)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 300<<20))
}

// MARK: Jellyfin

// Login is a person's Jellyfin sign-in.
type Login struct {
	Token, ID, Name string
	Admin           bool
}

func (h *Hub) jellyfinLogin(ctx context.Context, p store.Provider, user, password string) (Login, error) {
	body, _ := json.Marshal(map[string]string{"Username": user, "Pw": password})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.URL+"/Users/AuthenticateByName", bytes.NewReader(body))
	if err != nil {
		return Login{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	// Jellyfin keeps one sign-in per device id: one for each person, so they don't end each other's.
	req.Header.Set("Authorization", fmt.Sprintf(`MediaBrowser Client="Diffuse", Device="Diffuse", DeviceId="diffuse-%s-%s", Version="%s"`, h.Store.ServerID(), store.NewID(), h.Version))
	raw, err := h.do(req)
	if err != nil {
		return Login{}, err
	}
	var out struct {
		AccessToken string
		User        struct {
			Id, Name string
			Policy   struct{ IsAdministrator bool }
		}
	}
	if json.Unmarshal(raw, &out) != nil || out.AccessToken == "" || out.User.Id == "" {
		return Login{}, errors.New("that address doesn't answer like Jellyfin")
	}
	return Login{Token: out.AccessToken, ID: out.User.Id, Name: out.User.Name, Admin: out.User.Policy.IsAdministrator}, nil
}

func (h *Hub) jellyfin(ctx context.Context, p store.Provider, token, path string) ([]byte, error) {
	return h.fetch(ctx, p.URL+path, http.Header{"Authorization": {`MediaBrowser Token="` + token + `"`}})
}

// Jellyfin is the connected Jellyfin server.
func (h *Hub) Jellyfin() (store.Provider, bool) {
	list := h.Store.Providers(store.ProviderJellyfin)
	if len(list) == 0 {
		return store.Provider{}, false
	}
	return list[0], true
}

// Verify signs a person in with their Jellyfin account, and returns their account here.
func (h *Hub) Verify(ctx context.Context, name, password string) (store.Account, string, error) {
	p, ok := h.Jellyfin()
	if !ok || password == "" {
		return store.Account{}, "", ErrSignIn
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	login, err := h.jellyfinLogin(ctx, p, name, password)
	if err != nil {
		return store.Account{}, "", err
	}
	id := AccountID(login.ID)
	if _, err := h.Store.Account(id); errors.Is(err, store.ErrNotFound) {
		if err := h.Store.PutAccount(store.Account{ID: id, Name: login.Name, JellyfinID: login.ID, Packages: []string{}, CreatedAt: time.Now().UTC()}); err != nil {
			return store.Account{}, "", err
		}
		// Their packages, before they see anything.
		if err := h.SyncAccounts(ctx, p); err != nil {
			h.Log.Warn("couldn't read accounts from Jellyfin", "err", err.Error())
		}
	}
	a, err := h.Store.Account(id)
	return a, login.Token, err
}

// AccountID is the account of a Jellyfin user.
func AccountID(jellyfinID string) string { return "jf-" + strings.ReplaceAll(jellyfinID, "-", "") }

const pluginID = "a3d7e1f0-8c2b-4a56-b9d1-3f4e6c8a0b72" // the Zedtel plugin for Jellyfin

type pluginConfig struct {
	Packages   []struct{ Name, Channels string }
	Grants     []struct{ UserName, Packages string }
	SkipAdmins bool
}

// SyncAccounts follows Jellyfin's users: new ones get an account, disabled and deleted ones
// can't sign in, and with SyncPackages everyone has the packages the plugin gives them. When
// something can't be read, everything stays as it was.
func (h *Hub) SyncAccounts(ctx context.Context, p store.Provider) error {
	raw, err := h.jellyfin(ctx, p, p.Secret, "/Users")
	if errors.Is(err, ErrSignIn) {
		return errors.New("accounts and packages need the Jellyfin account Diffuse signs in with to be an administrator")
	}
	if err != nil {
		return err
	}
	var users []struct {
		Id, Name string
		Policy   struct{ IsAdministrator, IsDisabled bool }
	}
	if err := json.Unmarshal(raw, &users); err != nil || len(users) == 0 {
		return errors.New("Jellyfin's list of users can't be read")
	}
	var cfg *pluginConfig
	if p.SyncPackages {
		raw, err := h.jellyfin(ctx, p, p.Secret, "/Plugins/"+pluginID+"/Configuration")
		if err != nil {
			return fmt.Errorf("the packages in Jellyfin's Zedtel plugin can't be read: %w", err)
		}
		cfg = &pluginConfig{}
		if err := json.Unmarshal(raw, cfg); err != nil {
			return errors.New("the packages in Jellyfin's Zedtel plugin can't be read")
		}
		packages := []store.Package{}
		for _, x := range cfg.Packages {
			if x.Name != "" {
				packages = append(packages, store.Package{Name: x.Name, Channels: x.Channels})
			}
		}
		if fmt.Sprint(packages) != fmt.Sprint(h.Store.Packages()) {
			if err := h.Store.SetPackages(packages); err != nil {
				return err
			}
		}
	}
	return h.Store.UpdateAccounts(func(all map[string]store.Account) bool {
		changed := false
		seen := map[string]bool{}
		for _, u := range users {
			id := AccountID(u.Id)
			seen[id] = true
			a, ok := all[id]
			if !ok {
				a = store.Account{ID: id, JellyfinID: u.Id, Packages: []string{}, CreatedAt: time.Now().UTC()}
			}
			was := fmt.Sprint(a)
			a.Name, a.Disabled = u.Name, u.Policy.IsDisabled
			if cfg != nil {
				a.AllChannels = cfg.SkipAdmins && u.Policy.IsAdministrator
				a.Packages = []string{}
				for _, g := range cfg.Grants {
					if strings.EqualFold(g.UserName, u.Name) {
						a.Packages = split(g.Packages)
					}
				}
			}
			if !ok || was != fmt.Sprint(a) {
				all[id] = a
				changed = true
			}
		}
		for id, a := range all {
			if a.JellyfinID != "" && !seen[id] && !a.Disabled {
				a.Disabled = true
				all[id] = a
				changed = true
			}
		}
		return changed
	})
}

func split(s string) []string {
	out := []string{}
	for _, x := range strings.Split(s, ",") {
		if x = strings.TrimSpace(x); x != "" {
			out = append(out, x)
		}
	}
	return out
}

// Visible returns which of some Jellyfin items a person may see.
func (h *Hub) Visible(ctx context.Context, token, userID string, ids []string) map[string]bool {
	out := map[string]bool{}
	p, ok := h.Jellyfin()
	if !ok || token == "" || len(ids) == 0 {
		return out
	}
	q := url.Values{"userId": {userID}, "ids": {strings.Join(ids, ",")}, "recursive": {"true"}}
	raw, err := h.jellyfin(ctx, p, token, "/Items?"+q.Encode())
	if err != nil {
		return out
	}
	var page struct{ Items []struct{ Id string } }
	_ = json.Unmarshal(raw, &page)
	for _, x := range page.Items {
		out[x.Id] = true
	}
	return out
}

// Open says how ffmpeg reads a library item: the file when it's here, else through Jellyfin.
func (h *Hub) Open(x library.Item) (input, headers string, err error) {
	if x.Path != "" {
		if _, err := os.Stat(x.Path); err == nil {
			return x.Path, "", nil
		}
	}
	if x.Remote == "" {
		return "", "", fmt.Errorf("the file is gone: %s", x.Path)
	}
	p, err := h.Store.Provider(x.Source)
	if err != nil {
		return "", "", err
	}
	return p.URL + x.Remote, `Authorization: MediaBrowser Token="` + p.Secret + "\"\r\n", nil
}

// MARK: Refreshing

// Run keeps every provider current until ctx ends.
func (h *Hub) Run(ctx context.Context) {
	t := time.NewTicker(syncEvery)
	defer t.Stop()
	for {
		for _, p := range h.Store.Providers() {
			age := time.Since(p.CheckedAt)
			if age > refreshEvery || (p.Error != "" && age > retryAfter) {
				go h.Refresh(ctx, p.ID)
			} else if p.Kind == store.ProviderJellyfin {
				if err := h.SyncAccounts(ctx, p); err != nil && ctx.Err() == nil {
					h.Log.Warn("couldn't follow Jellyfin's accounts", "err", err.Error())
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Busy reports whether a provider is being read.
func (h *Hub) Busy(id string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.busy[id]
}

// Refresh reads a provider's channels, guide or library again.
func (h *Hub) Refresh(ctx context.Context, id string) {
	h.mu.Lock()
	if h.busy[id] {
		h.mu.Unlock()
		return
	}
	if h.busy == nil {
		h.busy = map[string]bool{}
	}
	h.busy[id] = true
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(h.busy, id)
		h.mu.Unlock()
	}()
	p, err := h.Store.Provider(id)
	if err != nil {
		return
	}
	items, err := h.read(ctx, p)
	if ctx.Err() != nil {
		return
	}
	if err := h.Store.UpdateProvider(id, func(x *store.Provider) {
		x.CheckedAt, x.Error = time.Now().UTC(), ""
		if err != nil {
			x.Error = err.Error()
		}
		if items >= 0 {
			x.Items = items
		}
	}); err != nil { // deleted meanwhile
		h.Library.Remove(id)
		return
	}
	if err != nil {
		h.Log.Warn("a provider couldn't be read", "provider", p.Name, "err", err.Error())
	} else {
		h.Log.Info("provider read", "provider", p.Name, "items", items)
	}
	if IsLibrary(p.Kind) && h.LibraryChanged != nil {
		h.LibraryChanged()
	}
}

// read returns how many channels or videos there are now, or -1 when that isn't known.
func (h *Hub) read(ctx context.Context, p store.Provider) (int, error) {
	switch p.Kind {
	case store.ProviderFolder:
		items, err := library.ScanFolder(ctx, h.FFprobe, p.URL, h.Library.Items(p.ID))
		if err != nil {
			return -1, err
		}
		return len(items), h.Library.Replace(p.ID, items)
	case store.ProviderJellyfin:
		items, err := library.ReadJellyfin(ctx, p.UserID, func(ctx context.Context, path string) ([]byte, error) { return h.jellyfin(ctx, p, p.Secret, path) })
		if err != nil {
			return -1, err
		}
		if err := h.Library.Replace(p.ID, items); err != nil {
			return -1, err
		}
		return len(items), h.SyncAccounts(ctx, p)
	case store.ProviderIPTV, store.ProviderXtream, store.ProviderHDHomeRun:
		return h.readChannels(ctx, p)
	case store.ProviderCalibre:
		_, err := h.calibre(ctx, p, p.URL)
		return -1, err
	case store.ProviderPinePods:
		_, err := h.fetch(ctx, p.URL+"/api/data/get_user", http.Header{"Api-Key": {p.Secret}})
		return -1, err
	case store.ProviderRadio:
		_, err := h.fetch(ctx, p.URL+"/stations.json", nil)
		return -1, err
	}
	return -1, nil
}

func (h *Hub) xtream(p store.Provider, path string, more url.Values) string {
	q := url.Values{"username": {p.User}, "password": {p.Secret}}
	for k, v := range more {
		q[k] = v
	}
	return p.URL + path + "?" + q.Encode()
}

// channels reads a source's channels, filtered and renumbered, with ids of their own.
func (h *Hub) channels(ctx context.Context, p store.Provider) ([]store.Channel, error) {
	var list []store.Channel
	switch p.Kind {
	case store.ProviderHDHomeRun:
		raw, err := h.fetch(ctx, p.URL+"/lineup.json", nil)
		if err != nil {
			return nil, err
		}
		var lineup []struct{ GuideNumber, GuideName, URL string }
		if err := json.Unmarshal(raw, &lineup); err != nil {
			return nil, errors.New("that address doesn't answer like an HDHomeRun")
		}
		for _, x := range lineup {
			if x.URL != "" {
				list = append(list, store.Channel{ID: x.GuideNumber, Number: x.GuideNumber, Name: x.GuideName, TVGID: x.GuideNumber, Group: "Antenna", StreamURL: x.URL})
			}
		}
	default:
		address := p.URL
		if p.Kind == store.ProviderXtream {
			address = h.xtream(p, "/get.php", url.Values{"type": {"m3u_plus"}, "output": {"ts"}})
		}
		raw, err := h.fetch(ctx, address, nil)
		if err != nil {
			return nil, err
		}
		if list, err = m3u.Parse(bytes.NewReader(raw)); err != nil {
			return nil, err
		}
	}
	include, err := regexp.Compile("(?i)" + p.Include)
	if err != nil {
		return nil, err
	}
	exclude, err := regexp.Compile("(?i)" + p.Exclude)
	if err != nil {
		return nil, err
	}
	out := list[:0]
	for _, c := range list {
		text := c.Name + "\n" + c.Group
		if !include.MatchString(text) || (p.Exclude != "" && exclude.MatchString(text)) {
			continue
		}
		if p.FirstNumber > 0 {
			c.Number = strconv.Itoa(p.FirstNumber + len(out))
		}
		// Two providers may use the same ids.
		c.ID = p.ID + "-" + c.ID
		out = append(out, c)
	}
	if len(out) == 0 {
		if len(list) > 0 {
			return nil, errors.New("the filter leaves no channels")
		}
		return nil, errors.New("it has no channels")
	}
	return out, nil
}

func (h *Hub) readChannels(ctx context.Context, p store.Provider) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	list, err := h.channels(ctx, p)
	if err != nil {
		return -1, err // the channels it had stay
	}
	if _, err := h.Store.Provider(p.ID); err != nil {
		return -1, err
	}
	if err := h.Store.ReplaceChannels(p.ID, list); err != nil {
		return -1, err
	}
	address := p.Guide
	if p.Kind == store.ProviderXtream {
		address = h.xtream(p, "/xmltv.php", nil)
	}
	if address == "" {
		return len(list), nil
	}
	raw, err := h.fetch(ctx, address, nil)
	if err != nil {
		return len(list), fmt.Errorf("the guide: %w", err)
	}
	guide, err := xmltv.Parse(bytes.NewReader(raw))
	if err != nil {
		return len(list), fmt.Errorf("the guide: %w", err)
	}
	byGuideID := map[string][]string{}
	for _, c := range list {
		if c.TVGID != "" {
			byGuideID[c.TVGID] = append(byGuideID[c.TVGID], c.ID)
		}
	}
	var programmes []store.Programme
	for _, x := range guide.Programmes {
		for _, id := range byGuideID[x.ChannelID] {
			y := x
			y.ID, y.ChannelID = x.ID+"-"+id, id
			programmes = append(programmes, y)
		}
	}
	return len(list), h.Store.ReplaceGuide(map[string][]store.Programme{p.ID: programmes}, time.Now().Add(-6*time.Hour))
}
