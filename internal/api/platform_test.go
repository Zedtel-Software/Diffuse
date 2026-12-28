package api

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Zedtel-Software/diffuse/internal/auth"
	"github.com/Zedtel-Software/diffuse/internal/store"
)

// jellyfin is a small stand-in: two users, the Zedtel plugin's packages, an item, a stream.
type jellyfin struct {
	*httptest.Server
	mu       sync.Mutex
	grants   string // nat's packages
	disabled bool   // nat
	seen     []string
	queries  []string
}

func newJellyfin(t *testing.T) *jellyfin {
	j := &jellyfin{}
	users := map[string][2]string{"boss": {"boss-pw", "u1"}, "nat": {"nat-pw", "u2"}}
	mux := http.NewServeMux()
	token := func(r *http.Request) string {
		h := r.Header.Get("Authorization")
		if i := strings.Index(h, `Token="`); i >= 0 {
			return strings.Trim(h[i+7:], `"`)
		}
		return r.URL.Query().Get("ApiKey")
	}
	reply := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(v)
	}
	guard := func(admin bool, fn http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			j.mu.Lock()
			j.seen = append(j.seen, token(r))
			j.queries = append(j.queries, r.URL.String())
			j.mu.Unlock()
			if r.Header.Get("Cookie") != "" {
				t.Error("Diffuse's cookie reached Jellyfin")
			}
			if tok := token(r); tok != "real-u1" && (admin || tok != "real-u2") {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			fn(w, r)
		}
	}
	mux.HandleFunc("POST /Users/AuthenticateByName", func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Username, Pw string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		u, ok := users[in.Username]
		if !ok || u[0] != in.Pw {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		reply(w, map[string]any{"AccessToken": "real-" + u[1], "User": map[string]any{"Id": u[1], "Name": in.Username, "Policy": map[string]any{"IsAdministrator": u[1] == "u1"}}})
	})
	mux.HandleFunc("GET /Users", guard(true, func(w http.ResponseWriter, r *http.Request) {
		j.mu.Lock()
		defer j.mu.Unlock()
		reply(w, []any{map[string]any{"Id": "u1", "Name": "boss", "Policy": map[string]any{"IsAdministrator": true}},
			map[string]any{"Id": "u2", "Name": "nat", "Policy": map[string]any{"IsDisabled": j.disabled}}})
	}))
	mux.HandleFunc("GET /Plugins/{id}/Configuration", guard(true, func(w http.ResponseWriter, r *http.Request) {
		j.mu.Lock()
		defer j.mu.Unlock()
		reply(w, map[string]any{"SkipAdmins": true, "Packages": []any{map[string]any{"Name": "premium", "Tag": "pkg-premium", "Channels": "200-299, 500-599"}, map[string]any{"Name": "adult", "Tag": "pkg-adult", "Channels": "900-999"}},
			"Grants": []any{map[string]any{"UserName": "Nat", "Packages": j.grants}}})
	}))
	mux.HandleFunc("GET /Items", guard(false, func(w http.ResponseWriter, r *http.Request) {
		reply(w, map[string]any{"TotalRecordCount": 1, "Items": []any{map[string]any{"Id": "i1", "Name": "Heat", "Type": "Movie", "RunTimeTicks": 6e10, "Path": "/nowhere/Heat (1995).mkv",
			"TranscodingUrl": "/videos/i1/master.m3u8?ApiKey=" + token(r), "Link": j.URL + "/web"}}})
	}))
	mux.HandleFunc("GET /Items/abc123/Images/Primary", func(w http.ResponseWriter, r *http.Request) {
		if token(r) != "" {
			t.Error("a public picture was fetched with a token")
		}
		w.Header().Set("Content-Type", "image/png")
		_, _ = io.WriteString(w, "PNG")
	})
	mux.HandleFunc("GET /videos/i1/master.m3u8", guard(false, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-mpegURL")
		fmt.Fprintf(w, "#EXTM3U\nmain.m3u8?ApiKey=%s\n", token(r))
	}))
	j.Server = httptest.NewServer(mux)
	t.Cleanup(j.Close)
	return j
}

func (h *harness) as(name, password string) {
	h.t.Helper()
	var out struct{ Token string }
	if resp := h.do("POST", "/api/v1/login", fmt.Sprintf(`{"username":%q,"password":%q,"client":"test"}`, name, password), &out); resp.StatusCode != 200 {
		h.t.Fatalf("login as %s: %d", name, resp.StatusCode)
	}
	h.token = out.Token
}

func (h *harness) text(method, path, body string, headers ...string) (int, string) {
	h.t.Helper()
	resp := h.do(method, path, body, nil, headers...)
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

func (h *harness) addJellyfin(j *jellyfin) string {
	h.t.Helper()
	var p struct{ ID, Secret, Error string }
	if resp := h.do("POST", "/api/v1/providers", fmt.Sprintf(`{"kind":"jellyfin","url":%q,"user":"boss","secret":"boss-pw","syncPackages":true}`, j.URL), &p); resp.StatusCode != 201 || p.Secret != "" {
		h.t.Fatalf("adding Jellyfin: %d %+v", resp.StatusCode, p)
	}
	h.settle()
	return p.ID
}

// settle waits for the background refresh.
func (h *harness) settle() {
	for i := 0; i < 200; i++ {
		busy := false
		for _, p := range h.store.Providers() {
			busy = busy || p.CheckedAt.IsZero() || h.api.Providers.Busy(p.ID)
		}
		if !busy {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	h.t.Fatal("providers still busy")
}

func TestPackagesDecideWhatAnAccountSees(t *testing.T) {
	j := newJellyfin(t)
	h := newHarness(t, "hunter2", 4)
	h.login("hunter2")
	h.addJellyfin(j)
	start := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	for id, number := range map[string]string{"basic": "301", "prem": "210", "adult": "950", "none": ""} {
		_ = h.store.PutChannel(store.Channel{ID: id, Number: number, Name: "Name-" + id, StreamURL: "http://user:pass@tv.invalid/" + id, Source: "manual"})
	}
	guide := map[string][]store.Programme{"": {}}
	for _, id := range []string{"basic", "prem"} {
		guide[""] = append(guide[""], store.Programme{ID: "p-" + id, ChannelID: id, Title: "Show-" + id, Start: start, Stop: start.Add(time.Hour)})
		_ = h.store.PutRecording(store.Recording{ID: "r-" + id, Title: "Rec-" + id, ChannelID: id, StreamURL: "http://user:pass@tv.invalid/" + id, Status: store.StatusCompleted, Start: start})
		_ = h.store.PutSeries(store.Series{ID: "s-" + id, Title: "Series-" + id, ChannelID: id, StreamURL: "http://tv.invalid", Cancelled: true})
	}
	_ = h.store.ReplaceGuide(guide, time.Now())

	h.as("nat", "nat-pw")
	nat := h.token
	// Without premium: nothing may even mention it.
	for _, path := range []string{"/channels", "/guide", "/recordings", "/series", "/live", "/status"} {
		code, body := h.text("GET", "/api/v1"+path, "")
		if code != 200 || strings.Contains(body, "prem") || strings.Contains(body, "adult") || strings.Contains(body, "user:pass") {
			t.Errorf("%s leaks: %d %s", path, code, body)
		}
		if strings.HasPrefix(path, "/ch") && (!strings.Contains(body, "Name-basic") || !strings.Contains(body, "Name-none")) {
			t.Errorf("basic channels are missing: %s", body)
		}
	}
	for _, x := range [][3]string{
		{"POST", "/live", `{"channelId":"prem"}`},
		{"GET", "/recordings/r-prem", ""},
		{"GET", "/recordings/r-prem/hls/index.m3u8", ""},
		{"POST", "/recordings/r-prem/exports", `{"format":"mp4"}`},
		{"POST", "/recordings", `{"programmeId":"p-prem"}`},
		{"POST", "/recordings", fmt.Sprintf(`{"channelId":"prem","start":%q,"durationSeconds":60}`, start.Format(time.RFC3339))},
		{"POST", "/recordings", fmt.Sprintf(`{"channelId":"prem","programmeId":"p-basic","start":%q}`, start.Format(time.RFC3339))},
		{"POST", "/series", `{"channelId":"prem","weekdays":[1],"startLocal":"20:00","durationSeconds":60}`},
		{"DELETE", "/series/s-prem", ""},
	} {
		if code, body := h.text(x[0], "/api/v1"+x[1], x[2]); code != 404 {
			t.Errorf("%s %s %s: %d %s", x[0], x[1], x[2], code, body)
		}
	}
	// Setup, addresses and other people's recordings are out of reach.
	for _, x := range [][3]string{
		{"POST", "/recordings", fmt.Sprintf(`{"streamUrl":"http://tv.invalid/prem","start":%q,"durationSeconds":60}`, start.Format(time.RFC3339))},
		{"POST", "/recordings", fmt.Sprintf(`{"channelId":"basic","streamUrl":"http://tv.invalid/prem","start":%q,"durationSeconds":60}`, start.Format(time.RFC3339))},
		{"DELETE", "/recordings/r-basic", ""}, {"PATCH", "/recordings/r-basic", `{"title":"mine"}`},
		{"GET", "/providers", ""}, {"POST", "/providers", "{}"}, {"GET", "/accounts", ""}, {"PUT", "/packages", "{}"}, {"GET", "/stations", ""},
		{"POST", "/channels", "{}"}, {"PUT", "/sources", "{}"}, {"GET", "/logs", ""}, {"PUT", "/channels/exit", "{}"}, {"POST", "/storage", "{}"},
	} {
		if code, body := h.text(x[0], "/api/v1"+x[1], x[2]); code != 403 {
			t.Errorf("%s %s: %d %s", x[0], x[1], code, body)
		}
	}
	// Their own recordings are theirs.
	var mine struct{ ID string }
	if resp := h.do("POST", "/api/v1/recordings", `{"programmeId":"p-basic"}`, &mine); resp.StatusCode != 201 {
		t.Fatalf("recording a basic channel: %d", resp.StatusCode)
	}
	if code, _ := h.text("POST", "/api/v1/recordings/"+mine.ID+"/cancel", ""); code != 200 {
		t.Errorf("cancelling their own: %d", code)
	}
	// Playlist links follow the account.
	var links struct{ Playlist, Guide string }
	h.do("GET", "/api/v1/playlist", "", &links)
	key := links.Playlist[strings.Index(links.Playlist, "?"):]
	for _, path := range []string{"/iptv/channels.m3u", "/iptv/xmltv.xml"} {
		if code, body := h.text("GET", path+key, ""); code != 200 || !strings.Contains(body, "basic") || strings.Contains(body, "prem") || strings.Contains(body, "user:pass") {
			t.Errorf("%s: %d %s", path, code, body)
		}
	}
	if code, _ := h.text("GET", "/iptv/channel/prem.ts"+key, ""); code != 404 {
		t.Errorf("premium stream with a basic key: %d", code)
	}
	if code, _ := h.text("GET", "/iptv/channels.m3u?key=", ""); code != 403 {
		t.Errorf("no key: %d", code)
	}

	// The grant is given in Jellyfin, and it's there on the next sync, without signing in again.
	sync := func() {
		p, _ := h.api.Providers.Jellyfin()
		if err := h.api.Providers.SyncAccounts(t.Context(), p); err != nil {
			t.Fatal(err)
		}
	}
	j.mu.Lock()
	j.grants = "premium"
	j.mu.Unlock()
	sync()
	if _, body := h.text("GET", "/api/v1/channels", ""); !strings.Contains(body, "prem") || strings.Contains(body, "adult") {
		t.Errorf("with premium: %s", body)
	}
	// Packages are Jellyfin's to change; the administrator there sees everything but runs nothing here.
	h.login("hunter2")
	if code, _ := h.text("PUT", "/api/v1/packages", `{"packages":[]}`); code != 409 {
		t.Errorf("changing managed packages: %d", code)
	}
	h.as("boss", "boss-pw")
	if _, body := h.text("GET", "/api/v1/channels", ""); !strings.Contains(body, "adult") {
		t.Errorf("Jellyfin's administrator misses channels: %s", body)
	}
	if code, _ := h.text("GET", "/api/v1/providers", ""); code != 403 {
		t.Errorf("Jellyfin's administrator manages Diffuse: %d", code)
	}
	// Disabled there, signed out here.
	j.mu.Lock()
	j.disabled = true
	j.mu.Unlock()
	sync()
	h.token = nat
	if code, _ := h.text("GET", "/api/v1/channels", ""); code != 401 {
		t.Errorf("a disabled user is still in: %d", code)
	}
	if code, _ := h.text("GET", "/iptv/channels.m3u"+key, ""); code != 403 {
		t.Errorf("a disabled user's playlist: %d", code)
	}
}

func TestAppsReachProvidersThroughDiffuse(t *testing.T) {
	j := newJellyfin(t)
	h := newHarness(t, "hunter2", 2)
	h.login("hunter2")
	id := h.addJellyfin(j)
	if code, body := h.text("GET", "/api/v1/providers", ""); code != 200 || strings.Contains(body, "real-") || strings.Contains(body, "boss-pw") {
		t.Errorf("providers: %d %s", code, body)
	}

	h.as("nat", "nat-pw")
	var sources struct {
		Jellyfin struct{ URL, User, UserID, Token string }
	}
	h.do("GET", "/api/v1/sources", "", &sources)
	jf := sources.Jellyfin
	if jf.URL != h.srv.URL+"/api/v1/connect/"+id || jf.User != "nat" || jf.UserID != "u2" || jf.Token != h.token {
		t.Fatalf("sources %+v", sources)
	}
	get := func(path, authorization string) (int, string) {
		req, _ := http.NewRequest("GET", jf.URL+path, nil)
		if authorization != "" {
			req.Header.Set("Authorization", authorization)
		}
		req.AddCookie(&http.Cookie{Name: "transfuse_session", Value: h.token})
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(raw)
	}
	header := `MediaBrowser Client="Transfuse", Device="iPad", DeviceId="d1", Version="1", Token="` + jf.Token + `"`
	code, body := get("/Items?userId=u2", header)
	if code != 200 || !strings.Contains(body, "Heat") || strings.Contains(body, "real-") || !strings.Contains(body, "ApiKey="+h.token) || strings.Contains(body, j.URL) {
		t.Errorf("items: %d %s", code, body)
	}
	j.mu.Lock()
	if last := j.seen[len(j.seen)-1]; last != "real-u2" {
		t.Errorf("nat's request went out as %q", last)
	}
	j.mu.Unlock()
	if code, body := get("/videos/i1/master.m3u8?ApiKey="+jf.Token, ""); code != 200 || strings.Contains(body, "real-") || !strings.Contains(body, "ApiKey="+h.token) {
		t.Errorf("playlist: %d %s", code, body)
	}
	// Pictures need no token, as at Jellyfin; nothing else goes without, and the cookie doesn't count.
	if code, body := get("/Items/abc123/Images/Primary?tag=x", ""); code != 200 || body != "PNG" {
		t.Errorf("picture: %d %s", code, body)
	}
	for _, path := range []string{"/Items?userId=u2", "/Users", "/Items/abc123/Images/../../../Users", "/Items/abc123/Images/%2e%2e/%2e%2e/%2e%2e/Users"} {
		if code, body := get(path, ""); code != 401 && code != 404 {
			t.Errorf("%s without a token: %d %s", path, code, body)
		}
	}
	if code, _ := get("/Items", `MediaBrowser Token="real-u2"`); code != 401 {
		t.Errorf("Jellyfin's own token is no way into Diffuse: %d", code)
	}

	// An account without a Jellyfin user never gets somebody else's.
	h.login("hunter2")
	if code, body := h.text("POST", "/api/v1/accounts", `{"name":"guest","password":"guest-password","packages":["premium"]}`); code != 201 {
		t.Fatalf("account: %d %s", code, body)
	}
	h.as("Guest", "guest-password")
	if _, body := h.text("GET", "/api/v1/sources", ""); strings.Contains(body, "jellyfin") {
		t.Errorf("guest's sources: %s", body)
	}
	if code, _ := h.text("GET", "/api/v1/connect/"+id+"/Items", ""); code != 403 {
		t.Errorf("guest at Jellyfin: %d", code)
	}
}

func TestSavedSourcesStayTheAdministrators(t *testing.T) {
	h := newHarness(t, "hunter2", 2)
	h.login("hunter2")
	h.do("PUT", "/api/v1/sources", `{"pinepods":{"url":"http://pods","key":"household"},"jellyfin":{"url":"http://x/api/v1/connect/old","token":"t"}}`, nil)
	_, body := h.text("GET", "/api/v1/sources", "")
	if !strings.Contains(body, "household") || strings.Contains(body, "connect/old") {
		t.Errorf("administrator: %s", body)
	}
	h.do("POST", "/api/v1/accounts", `{"name":"kid","password":"kid-password"}`, nil)
	h.do("PUT", "/api/v1/profiles", `[{"name":"Boss"}]`, nil)
	h.as("kid", "kid-password")
	if _, body := h.text("GET", "/api/v1/sources", ""); strings.Contains(body, "household") {
		t.Errorf("an account got the household's keys: %s", body)
	}
	if _, body := h.text("GET", "/api/v1/profiles", ""); strings.Contains(body, "Boss") {
		t.Errorf("an account got the household's profiles: %s", body)
	}
}

func TestIPTVProvider(t *testing.T) {
	broken := false
	tv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if broken {
			w.WriteHeader(500)
			return
		}
		if r.URL.Path == "/epg.xml" {
			now := time.Now().UTC().Format("20060102150405 +0000")
			later := time.Now().Add(time.Hour).UTC().Format("20060102150405 +0000")
			fmt.Fprintf(w, `<tv><programme start="%s" stop="%s" channel="cbc"><title>The National</title></programme><programme start="%s" stop="%s" channel="other"><title>No</title></programme></tv>`, now, later, now, later)
			return
		}
		_, _ = io.WriteString(w, "#EXTM3U\n#EXTINF:-1 tvg-id=\"cbc\" group-title=\"News\",CBC\nhttp://tv/1\n#EXTINF:-1 group-title=\"News\",CTV\nhttp://tv/2\n#EXTINF:-1 group-title=\"Shopping\",Buy\nhttp://tv/3\n")
	}))
	defer tv.Close()
	h := newHarness(t, "", 2)
	var p struct{ ID string }
	for i := 0; i < 2; i++ { // the same playlist twice must not collide
		if resp := h.do("POST", "/api/v1/providers", fmt.Sprintf(`{"kind":"iptv","name":"TV","url":"%s/list.m3u","guide":"%s/epg.xml","exclude":"shopping","firstNumber":%d}`, tv.URL, tv.URL, 300+i*10), &p); resp.StatusCode != 201 {
			t.Fatalf("adding: %d", resp.StatusCode)
		}
	}
	h.settle()
	var channels []store.Channel
	h.do("GET", "/api/v1/channels", "", &channels)
	if len(channels) != 4 || channels[0].Number != "300" || channels[1].Number != "301" || channels[2].Number != "310" {
		t.Fatalf("channels %+v", channels)
	}
	var guide []store.Programme
	h.do("GET", "/api/v1/guide", "", &guide)
	if len(guide) != 2 || guide[0].Title != "The National" {
		t.Errorf("guide %+v", guide)
	}
	// A bad day at the provider keeps the channels.
	broken = true
	h.api.Providers.Refresh(t.Context(), p.ID)
	if x, _ := h.store.Provider(p.ID); x.Error == "" || len(h.store.Channels()) != 4 {
		t.Errorf("after a failure: %q, %d channels", x.Error, len(h.store.Channels()))
	}
	if code, _ := h.text("DELETE", "/api/v1/providers/"+p.ID, ""); code != 204 || len(h.store.Channels()) != 2 || len(h.store.Guide("", time.Now(), time.Now().Add(time.Hour))) != 1 {
		t.Errorf("deleting left %d channels", len(h.store.Channels()))
	}
	if code, body := h.text("POST", "/api/v1/providers", `{"kind":"iptv","url":"http://127.0.0.1:1/x"}`); code != 400 {
		t.Errorf("unreachable: %d %s", code, body)
	}
}

// A channel built from a folder can be watched and recorded like any other, without a tuner.
func TestBuiltChannel(t *testing.T) {
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " isn't installed")
		}
	}
	dir := filepath.Join(t.TempDir(), "TV", "Loop")
	_ = os.MkdirAll(dir, 0o755)
	for i := 1; i <= 2; i++ {
		if out, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "testsrc=s=320x180:r=30:d=7", "-f", "lavfi", "-i", "sine=d=7", "-c:v", "libx264", "-c:a", "aac",
			filepath.Join(dir, fmt.Sprintf("Loop S01E0%d.mp4", i))).CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, out)
		}
	}
	h := newHarness(t, "", 1)
	if resp := h.do("POST", "/api/v1/providers", fmt.Sprintf(`{"kind":"folder","url":%q}`, filepath.Dir(dir)), nil); resp.StatusCode != 201 {
		t.Fatalf("folder: %d", resp.StatusCode)
	}
	h.settle()
	var found struct{ Count int }
	h.do("GET", "/api/v1/library/search?q=show:loop", "", &found)
	if found.Count != 2 {
		t.Fatalf("found %d", found.Count)
	}
	body := `{"number":"210","name":"Loop TV","collections":[{"key":"loop","query":"show:loop","order":"chronological"}],"rotation":[{"collection":"loop","count":1}]}`
	var st struct {
		ID     string
		Status struct{ Error, Now string }
	}
	if resp := h.do("POST", "/api/v1/stations", body, &st); resp.StatusCode != 201 || st.Status.Now == "" {
		t.Fatalf("station: %d %+v", resp.StatusCode, st)
	}
	if code, _ := h.text("POST", "/api/v1/stations", body); code != 409 {
		t.Errorf("the same number twice: %d", code)
	}
	if code, text := h.text("POST", "/api/v1/stations", strings.NewReplacer("210", "211", `"chronological"`, `"chronological","start":"S09E09"`).Replace(body)); code != 400 || !strings.Contains(text, "S09E09") {
		t.Errorf("starting at an episode it doesn't have: %d %s", code, text)
	}
	var second struct {
		ID     string
		Status struct{ Now string }
	}
	h.do("POST", "/api/v1/stations", strings.NewReplacer("210", "211", `"chronological"`, `"chronological","start":"S01E02"`).Replace(body), &second)
	if !strings.Contains(second.Status.Now, "Loop S01E02") && !strings.Contains(second.Status.Now, "Episode 2") {
		t.Errorf("starting at the second episode: %+v", second)
	}
	h.do("DELETE", "/api/v1/stations/"+second.ID, "", nil)
	if code, _ := h.text("DELETE", "/api/v1/channels/"+st.ID, ""); code != 409 {
		t.Errorf("deleting a built channel as a plain one: %d", code)
	}
	var guide []store.Programme
	h.do("GET", "/api/v1/guide?channel="+st.ID, "", &guide)
	if len(guide) < 10 || guide[0].Title != "Loop" || guide[0].Episode != "S01E01" {
		t.Errorf("guide: %d entries, %+v", len(guide), guide[0])
	}

	var live struct{ ID, Viewer, PlaylistURL string }
	if resp := h.do("POST", "/api/v1/live", fmt.Sprintf(`{"channelId":%q}`, st.ID), &live); resp.StatusCode != 200 {
		t.Fatalf("live: %d", resp.StatusCode)
	}
	if n := h.api.Engine.BusyTuners(); n != 0 {
		t.Errorf("a built channel uses %d tuners", n)
	}
	var rec struct{ ID string }
	h.do("POST", "/api/v1/recordings", fmt.Sprintf(`{"channelId":%q,"start":%q,"durationSeconds":5}`, st.ID, time.Now().Format(time.RFC3339)), &rec)
	done := time.Now().Add(20 * time.Second)
	for time.Now().Before(done) {
		h.api.Engine.Tick()
		if r, _ := h.store.Recording(rec.ID); r.Status.Finished() {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if r, _ := h.store.Recording(rec.ID); r.Status != store.StatusCompleted || r.CapturedSeconds < 3 {
		t.Errorf("recording: %s %q %.1f s", r.Status, r.Error, r.CapturedSeconds)
	}
	if code, body := h.text("GET", live.PlaylistURL, ""); code != 200 || strings.Count(body, "#EXTINF") < 3 {
		t.Errorf("playlist: %d %s", code, body)
	}
	if code, _ := h.text("DELETE", "/api/v1/live/"+live.ID+"?viewer="+live.Viewer, ""); code != 204 {
		t.Errorf("leaving: %d", code)
	}
	// Other players read it by address. A channel from elsewhere takes the only tuner meanwhile.
	key, _ := h.api.playlistKey(auth.Person{Admin: true}, false)
	_ = h.store.PutChannel(store.Channel{ID: "elsewhere", Name: "Elsewhere", StreamURL: h.srv.URL + "/iptv/channel/" + st.ID + ".ts?key=" + key, Source: "manual"})
	for _, id := range []string{st.ID, "elsewhere"} {
		resp, err := http.Get(h.srv.URL + "/iptv/channel/" + id + ".ts?key=" + key)
		if err != nil {
			t.Fatal(err)
		}
		packet := make([]byte, 188*20)
		if _, err := io.ReadFull(resp.Body, packet); err != nil || packet[0] != 0x47 || packet[188] != 0x47 {
			t.Errorf("%s isn't a transport stream: %d %v", id, resp.StatusCode, err)
		}
		if id == "elsewhere" {
			if n := h.api.Engine.BusyTuners(); n != 1 {
				t.Errorf("another player uses %d tuners", n)
			}
			if code, _ := h.text("GET", "/iptv/channel/elsewhere.ts?key="+key, ""); code != 503 {
				t.Errorf("a second stream with one tuner: %d", code)
			}
		}
		resp.Body.Close()
	}
	for i := 0; i < 100 && h.api.Engine.BusyTuners() > 0; i++ {
		time.Sleep(50 * time.Millisecond)
	}
	if n := h.api.Engine.BusyTuners(); n != 0 {
		t.Errorf("the tuner isn't given back: %d", n)
	}
	_ = h.store.DeleteChannel("elsewhere")
	if code, _ := h.text("DELETE", "/api/v1/stations/"+st.ID, ""); code != 204 || len(h.store.Channels()) != 0 {
		t.Errorf("deleting: %d, %d channels left", code, len(h.store.Channels()))
	}
}

func TestPackageRanges(t *testing.T) {
	h := newHarness(t, "hunter2", 1)
	h.login("hunter2")
	for spec, ok := range map[string]bool{"200-299, 500-599": true, "215": true, "": false, "200-": false, "all": false, "299-200": false, "200-299,": false} {
		code, body := h.text("PUT", "/api/v1/packages", fmt.Sprintf(`{"packages":[{"name":"premium","channels":%q}]}`, spec))
		if (code == 200) != ok {
			t.Errorf("%q: %d %s", spec, code, body)
		}
	}
}
