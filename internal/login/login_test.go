package login

import "testing"

func TestLocalPath(t *testing.T) {
	for in, want := range map[string]string{
		"/?pkg=a":           "/?pkg=a",
		"":                  "/",
		"//evil.example":    "/",
		`/\evil.example`:    "/",
		"https://evil.test": "/",
		"/auth/login":       "/",
	} {
		if got := localPath(in); got != want {
			t.Errorf("localPath(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCheckAdmins(t *testing.T) {
	for _, c := range []struct{ named, open, login, ok bool }{
		{false, false, false, true},
		{false, false, true, true},
		{true, false, true, true},
		{false, true, false, true},
		{true, false, false, false}, // names need a login
		{false, true, true, false},  // open excludes a login
		{true, true, false, false},  // open excludes names
		{true, true, true, false},
	} {
		if err := CheckAdmins(c.named, c.open, c.login); (err == nil) != c.ok {
			t.Errorf("named %v, open %v, login %v: %v", c.named, c.open, c.login, err)
		}
	}
}
