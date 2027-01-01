package login

import "context"

const maxName = 200 // bytes of a user name that are kept

// WithUser returns a context that carries the GitHub login of a request.
func WithUser(ctx context.Context, u *User) context.Context {
	return context.WithValue(ctx, ghUserKey{}, u)
}

// WithSession returns a context that carries the OIDC session of a request.
func WithSession(ctx context.Context, s *Session) context.Context {
	return context.WithValue(ctx, oidcKey{}, s)
}

// SessionOf returns the OIDC session of a request, or nil.
func SessionOf(ctx context.Context) *Session {
	if s, ok := ctx.Value(oidcKey{}).(*Session); ok {
		return s
	}
	return nil
}

// Visitors names the logins of a request, as the store keeps them:
// "github:" and the GitHub login, "oidc:" and the user name, the verified
// address or the subject of the OIDC login. A request can have both.
func Visitors(ctx context.Context) []string {
	var out []string
	if u := UserOf(ctx); u != nil && u.Login != "" && !u.Bad.Load() {
		out = append(out, "github:"+u.Login)
	}
	if s := SessionOf(ctx); s != nil {
		for _, n := range []string{s.Name, s.Email, s.Sub} {
			if n != "" {
				out = append(out, "oidc:"+n[:min(len(n), maxName)])
				break
			}
		}
	}
	return out
}
