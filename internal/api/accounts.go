package api

import (
	"net/http"
	"strings"
	"time"

	"github.com/Zedtel-Software/diffuse/internal/auth"
	"github.com/Zedtel-Software/diffuse/internal/store"
)

func (s *Server) hasAccounts() bool {
	return !s.Auth.Open() && (len(s.Store.Providers(store.ProviderJellyfin)) > 0 || len(s.Store.Accounts()) > 0)
}

// packagesManaged: Jellyfin's Zedtel plugin says who has what, so it isn't changed here.
func (s *Server) packagesManaged() bool {
	for _, p := range s.Store.Providers(store.ProviderJellyfin) {
		if p.SyncPackages {
			return true
		}
	}
	return false
}

type accountView struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Admin       bool     `json:"admin"`
	AllChannels bool     `json:"allChannels"`
	Packages    []string `json:"packages"`
	Jellyfin    bool     `json:"jellyfin"`
	Disabled    bool     `json:"disabled"`
}

func viewAccount(a store.Account) accountView {
	return accountView{a.ID, a.Name, a.Admin, a.AllChannels, nonNil(a.Packages), a.JellyfinID != "", a.Disabled}
}

func (s *Server) listAccounts(w http.ResponseWriter, r *http.Request) {
	out := []accountView{}
	for _, a := range s.Store.Accounts() {
		out = append(out, viewAccount(a))
	}
	writeJSON(w, http.StatusOK, map[string]any{"accounts": out, "packages": s.Store.Packages(), "managed": s.packagesManaged(), "open": s.Auth.Open()})
}

type accountRequest struct {
	Name     *string   `json:"name"`
	Password *string   `json:"password"`
	Admin    *bool     `json:"admin"`
	Packages *[]string `json:"packages"`
}

// apply puts a request's changes on an account, or says what's wrong with them.
func (s *Server) apply(a *store.Account, req accountRequest) string {
	if req.Name != nil {
		name := strings.TrimSpace(*req.Name)
		if name == "" || len(name) > 60 {
			return "enter a name"
		}
		for _, x := range s.Store.Accounts() {
			if x.ID != a.ID && strings.EqualFold(x.Name, name) {
				return "there is already an account named " + x.Name
			}
		}
		a.Name = name
	}
	if req.Password != nil {
		if len(*req.Password) < 8 || len(*req.Password) > 72 {
			return "the password needs 8 to 72 characters"
		}
		hash, err := auth.HashPassword(*req.Password)
		if err != nil {
			return err.Error()
		}
		a.PasswordHash = hash
	}
	if req.Admin != nil {
		a.Admin = *req.Admin
	}
	if req.Packages != nil {
		a.Packages = []string{}
		for _, name := range *req.Packages {
			known := false
			for _, p := range s.Store.Packages() {
				known = known || p.Name == name
			}
			if !known {
				return "there is no package named " + name
			}
			a.Packages = append(a.Packages, name)
		}
	}
	return ""
}

func (s *Server) createAccount(w http.ResponseWriter, r *http.Request) {
	var req accountRequest
	if err := decode(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if s.Auth.Open() {
		writeError(w, http.StatusConflict, "set a password on this server first (PASSWORD); without one it is open to everyone on your network")
		return
	}
	if req.Name == nil || req.Password == nil {
		writeError(w, http.StatusBadRequest, "name and password are required")
		return
	}
	a := store.Account{ID: store.NewID(), Packages: []string{}, CreatedAt: time.Now().UTC()}
	if wrong := s.apply(&a, req); wrong != "" {
		writeError(w, http.StatusBadRequest, wrong)
		return
	}
	if err := s.Store.PutAccount(a); err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, viewAccount(a))
}

func (s *Server) updateAccount(w http.ResponseWriter, r *http.Request) {
	var req accountRequest
	if err := decode(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	a, err := s.Store.Account(r.PathValue("id"))
	if err != nil {
		s.fail(w, err)
		return
	}
	if a.JellyfinID != "" {
		if req.Name != nil || req.Password != nil {
			writeError(w, http.StatusConflict, "this name and password are Jellyfin's; change them there")
			return
		}
		if req.Packages != nil && s.packagesManaged() {
			writeError(w, http.StatusConflict, "packages are set up in Jellyfin (Dashboard › Live TV Packages)")
			return
		}
	}
	if wrong := s.apply(&a, req); wrong != "" {
		writeError(w, http.StatusBadRequest, wrong)
		return
	}
	if err := s.Store.PutAccount(a); err != nil {
		s.fail(w, err)
		return
	}
	if req.Password != nil {
		_ = s.Store.EndSessions(a.ID)
	}
	writeJSON(w, http.StatusOK, viewAccount(a))
}

func (s *Server) deleteAccount(w http.ResponseWriter, r *http.Request) {
	a, err := s.Store.Account(r.PathValue("id"))
	if err != nil {
		s.fail(w, err)
		return
	}
	if a.JellyfinID != "" && !a.Disabled {
		writeError(w, http.StatusConflict, "this account is Jellyfin's; disable or delete the user there")
		return
	}
	if err := s.Store.DeleteAccount(a.ID); err != nil {
		s.fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) putPackages(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Packages []store.Package `json:"packages"`
	}
	if err := decode(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if s.packagesManaged() {
		writeError(w, http.StatusConflict, "packages are set up in Jellyfin (Dashboard › Live TV Packages)")
		return
	}
	seen := map[string]bool{}
	for i := range req.Packages {
		p := &req.Packages[i]
		p.Name = strings.TrimSpace(p.Name)
		if p.Name == "" || strings.Contains(p.Name, ",") || seen[strings.ToLower(p.Name)] {
			writeError(w, http.StatusBadRequest, "every package needs its own name, without commas")
			return
		}
		seen[strings.ToLower(p.Name)] = true
		if !validRanges(p.Channels) {
			writeError(w, http.StatusBadRequest, p.Name+": write the channels like 200-299, 500-599, 215")
			return
		}
	}
	if err := s.Store.SetPackages(nonNil(req.Packages)); err != nil {
		s.fail(w, err)
		return
	}
	s.listAccounts(w, r)
}

// validRanges refuses what would silently leave channels open to everyone.
func validRanges(spec string) bool {
	for _, part := range strings.Split(spec, ",") {
		lo, _, _ := strings.Cut(strings.TrimSpace(part), "-")
		if !store.InRanges(part, lo) {
			return false
		}
	}
	return true
}
