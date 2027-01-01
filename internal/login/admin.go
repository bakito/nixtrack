package login

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"
)

// Admins says who may see the Redis statistics.
type Admins struct {
	Names map[string]bool // names of either login, in lower case
	Open  bool            // without a login: everyone
}

// Enabled reports whether anyone at all may see the statistics.
func (a *Admins) Enabled() bool { return len(a.Names) > 0 || a.Open }

// AdminsFromEnv reads NIXTRACK_ADMINS: names separated by commas or spaces,
// kept in lower case. A name counts for both logins: as a GitHub login, and
// as a subject, user name or verified address of the OIDC login.
func AdminsFromEnv() map[string]bool {
	m := map[string]bool{}
	for _, n := range strings.FieldsFunc(os.Getenv("NIXTRACK_ADMINS"), func(r rune) bool { return r == ',' || r == ' ' }) {
		m[strings.ToLower(n)] = true
	}
	return m
}

// CheckAdmins keeps the two ways to the statistics apart: named admins need
// a login, and the statistics for everyone are only for a server without one.
func CheckAdmins(named, open, login bool) error {
	switch {
	case open && named:
		return errors.New("-open-admin and NIXTRACK_ADMINS exclude each other")
	case open && login:
		return errors.New(
			"-open-admin is for a server without a login; with OIDC_ISSUER or GITHUB_CLIENT_ID, use NIXTRACK_ADMINS",
		)
	case named && !login:
		return errors.New("NIXTRACK_ADMINS names users of a login, so it needs one: OIDC_ISSUER or GITHUB_CLIENT_ID")
	}
	return nil
}

// IsGitHub reports whether a GitHub login is named in NIXTRACK_ADMINS.
func (a *Admins) IsGitHub(login string) bool {
	return login != "" && a.Names[strings.ToLower(login)]
}

// IsOIDC reports whether the OIDC session of the request belongs to
// someone named in NIXTRACK_ADMINS.
func (a *Admins) IsOIDC(ctx context.Context) bool {
	s, ok := ctx.Value(oidcKey{}).(*Session)
	if !ok {
		return false
	}
	for _, n := range []string{s.Sub, s.Name, s.Email} {
		if n != "" && a.Names[strings.ToLower(n)] {
			return true
		}
	}
	return false
}

// Is reports whether the request comes from an admin of either login.
// The names are the ones the login gave; they are read from its cookie.
// With -open-admin, which excludes a login, everyone is one.
func (a *Admins) Is(ctx context.Context) bool {
	if a.Open {
		return true
	}
	if u := UserOf(ctx); u != nil && a.IsGitHub(u.Login) {
		return true
	}
	return a.IsOIDC(ctx)
}

// WriteUser answers /api/user: what the page shows about the visitor. login
// is the GitHub login, empty when there is none.
func (a *Admins) WriteUser(w http.ResponseWriter, r *http.Request, login string, hasGH, required bool) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(struct {
		Login    string `json:"login"`
		GitHub   bool   `json:"github,omitempty"` // the GitHub login is configured
		Required bool   `json:"required,omitempty"`
		Admin    bool   `json:"admin,omitempty"` // may see the Redis statistics
	}{login, hasGH, required, a.Open || a.IsGitHub(login) || a.IsOIDC(r.Context())})
}
