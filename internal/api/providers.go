package api

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Zedtel-Software/diffuse/internal/auth"
	"github.com/Zedtel-Software/diffuse/internal/provider"
	"github.com/Zedtel-Software/diffuse/internal/store"
)

// providerView is a provider without its secret.
type providerView struct {
	store.Provider
	Secret    string `json:"secret,omitempty"` // hides the embedded one; always empty
	HasSecret bool   `json:"hasSecret"`
	Busy      bool   `json:"busy"`
}

func (s *Server) viewProvider(p store.Provider) providerView {
	return providerView{Provider: p, HasSecret: p.Secret != "", Busy: s.Providers.Busy(p.ID)}
}

func (s *Server) listProviders(w http.ResponseWriter, r *http.Request) {
	out := []providerView{}
	for _, p := range s.Store.Providers() {
		out = append(out, s.viewProvider(p))
	}
	writeJSON(w, http.StatusOK, map[string]any{"providers": out, "kinds": provider.Kinds, "open": s.Auth.Open()})
}

type providerRequest struct {
	Kind         string  `json:"kind"`
	Name         *string `json:"name"`
	URL          *string `json:"url"`
	Guide        *string `json:"guide"`
	User         *string `json:"user"`
	Secret       string  `json:"secret"`
	Include      *string `json:"include"`
	Exclude      *string `json:"exclude"`
	FirstNumber  *int    `json:"firstNumber"`
	Everyone     *bool   `json:"everyone"`
	Quotes       *bool   `json:"quotes"`
	SyncPackages *bool   `json:"syncPackages"`
}

func (req providerRequest) apply(p *store.Provider) {
	set := func(to *string, from *string) {
		if from != nil {
			*to = *from
		}
	}
	set(&p.Name, req.Name)
	set(&p.URL, req.URL)
	set(&p.Guide, req.Guide)
	set(&p.User, req.User)
	set(&p.Include, req.Include)
	set(&p.Exclude, req.Exclude)
	if req.FirstNumber != nil {
		p.FirstNumber = max(0, *req.FirstNumber)
	}
	for to, from := range map[*bool]*bool{&p.Everyone: req.Everyone, &p.Quotes: req.Quotes, &p.SyncPackages: req.SyncPackages} {
		if from != nil {
			*to = *from
		}
	}
}

func (s *Server) saveProvider(w http.ResponseWriter, r *http.Request, p store.Provider, req providerRequest, code int) {
	old := p
	req.apply(&p)
	if provider.Proxied(p.Kind) && s.Auth.Open() {
		writeError(w, http.StatusConflict, "set a password on this server first (PASSWORD): it will hold a sign-in, and is open to everyone on your network")
		return
	}
	// A saved secret is only for the address it was given for.
	if req.Secret == "" && old.Secret != "" && p.URL != old.URL {
		writeError(w, http.StatusBadRequest, "enter the password or key again for the new address")
		return
	}
	if err := s.Providers.Connect(r.Context(), &p, req.Secret); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if p.SyncPackages {
		if err := s.Providers.SyncAccounts(r.Context(), p); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	if err := s.Store.PutProvider(p); err != nil {
		s.fail(w, err)
		return
	}
	s.Log.Info("provider saved", "provider", p.Name, "kind", p.Kind)
	go s.Providers.Refresh(context.WithoutCancel(r.Context()), p.ID)
	writeJSON(w, code, s.viewProvider(p))
}

func (s *Server) createProvider(w http.ResponseWriter, r *http.Request) {
	var req providerRequest
	if err := decode(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	for _, kind := range []string{store.ProviderJellyfin, store.ProviderCalibre, store.ProviderPinePods} {
		if req.Kind == kind && len(s.Store.Providers(kind)) > 0 {
			writeError(w, http.StatusConflict, "there is one already, and the apps use one of these; change that one")
			return
		}
	}
	// Podcast subscriptions are personal, so they start out as the administrator's own.
	s.saveProvider(w, r, store.Provider{ID: store.NewID(), Kind: req.Kind, Everyone: req.Kind != store.ProviderPinePods, CreatedAt: time.Now().UTC()}, req, http.StatusCreated)
}

func (s *Server) updateProvider(w http.ResponseWriter, r *http.Request) {
	var req providerRequest
	if err := decode(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	p, err := s.Store.Provider(r.PathValue("id"))
	if err != nil {
		s.fail(w, err)
		return
	}
	s.saveProvider(w, r, p, req, http.StatusOK)
}

func (s *Server) deleteProvider(w http.ResponseWriter, r *http.Request) {
	p, err := s.Store.Provider(r.PathValue("id"))
	if err == nil {
		err = s.Store.DeleteProvider(p.ID)
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	s.Library.Remove(p.ID)
	if p.Kind == store.ProviderJellyfin {
		// Its people can't sign in any more. They're back if it is.
		_ = s.Store.UpdateAccounts(func(all map[string]store.Account) bool {
			for id, a := range all {
				if a.JellyfinID != "" {
					a.Disabled = true
					all[id] = a
				}
			}
			return true
		})
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) refreshProvider(w http.ResponseWriter, r *http.Request) {
	if _, err := s.Store.Provider(r.PathValue("id")); err != nil {
		s.fail(w, err)
		return
	}
	go s.Providers.Refresh(context.WithoutCancel(r.Context()), r.PathValue("id"))
	w.WriteHeader(http.StatusAccepted)
}

// MARK: Through Diffuse

// base is this server's address as the caller used it, with the path a reverse proxy serves it
// under when that is known (X-Forwarded-Prefix, or the public URL).
func (s *Server) base(r *http.Request) string {
	host := r.Host
	if u, err := url.Parse(s.PublicURL); err == nil && s.PublicURL != "" && strings.EqualFold(u.Host, host) {
		return s.PublicURL
	}
	scheme := "http"
	if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		scheme = "https"
	}
	prefix := strings.TrimRight(r.Header.Get("X-Forwarded-Prefix"), "/")
	if prefix != "" && !strings.HasPrefix(prefix, "/") {
		prefix = ""
	}
	return scheme + "://" + host + prefix
}

// credentials are what a person uses at a provider, or "" when it isn't for them.
func (s *Server) credentials(me auth.Person, p store.Provider) (secret, user, userID string, ok bool) {
	if !me.Admin && !p.Everyone {
		return "", "", "", false
	}
	if p.Kind == store.ProviderJellyfin {
		if me.Jellyfin != "" {
			return me.Jellyfin, me.Account.Name, me.Account.JellyfinID, true
		}
		if me.Account.ID != "" {
			return "", "", "", false // no Jellyfin user of their own: never somebody else's
		}
	}
	return p.Secret, p.User, p.UserID, true
}

// connect passes a request on to a provider. {path} is the path at the service.
func (s *Server) connect(w http.ResponseWriter, r *http.Request) {
	p, err := s.Store.Provider(r.PathValue("id"))
	if err != nil || !provider.Proxied(p.Kind) || s.Auth.Open() {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	path := "/" + r.PathValue("path")
	root := s.base(r) + "/api/v1/connect/" + p.ID
	token := provider.TokenFrom(r)
	me, signedIn := s.Auth.Who(token)
	if !signedIn {
		if provider.Public(p, r, path) {
			s.Providers.Proxy(w, r, p, path, root, "", "")
			return
		}
		if p.Kind == store.ProviderCalibre {
			w.Header().Set("WWW-Authenticate", `Basic realm="Diffuse"`)
		}
		writeError(w, http.StatusUnauthorized, "sign in required")
		return
	}
	secret, _, _, ok := s.credentials(me, p)
	if !ok {
		writeError(w, http.StatusForbidden, "this isn't part of your account")
		return
	}
	s.Providers.Proxy(w, r, p, path, root, token, secret)
}

// connected lists what an app reaches through here, in the shape of its saved sources: every
// address is this server's and every credential is the caller's own token.
func (s *Server) connected(r *http.Request) map[string]any {
	out := map[string]any{}
	if s.Providers == nil {
		return out
	}
	me := person(r)
	for _, p := range s.Store.Providers() {
		if !provider.Proxied(p.Kind) || out[p.Kind] != nil {
			continue
		}
		_, user, userID, ok := s.credentials(me, p)
		u, err := url.Parse(p.URL)
		if !ok || err != nil {
			continue
		}
		at := s.base(r) + "/api/v1/connect/" + p.ID + u.Path
		switch p.Kind {
		case store.ProviderJellyfin:
			out["jellyfin"] = map[string]string{"url": at, "user": user, "userID": userID, "token": me.Token}
		case store.ProviderCalibre:
			out["calibre"] = map[string]string{"url": at, "user": "diffuse", "password": me.Token}
		case store.ProviderPinePods:
			out["pinepods"] = map[string]string{"url": at, "key": me.Token}
		}
	}
	return out
}
