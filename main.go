// nixtrack shows where a nixpkgs package is in its update cycle:
// upstream release, r-ryantm queue, bot run, pull request, Hydra, channels.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"time"

	"golang.org/x/oauth2/endpoints"

	"nixtrack/internal/login"
	"nixtrack/internal/store"
	"nixtrack/internal/track"
	"nixtrack/internal/web"
)

// main reads the flags and the environment and puts the parts together: the
// tracker, the optional Redis, the page and the logins in front of it.
func main() {
	defAddr := "127.0.0.1:8080"
	if v := os.Getenv("NIXTRACK_ADDR"); v != "" {
		defAddr = v
	}
	addr := flag.String("addr", defAddr, "listen address; the default can be set with NIXTRACK_ADDR")
	pkg := flag.String("pkg", "", "default package (optional)")
	health := flag.Bool("health", false, "ask the nixtrack listening on -addr whether it is healthy, and exit with 0 or 1")
	openAdmin := flag.Bool("open-admin", os.Getenv("NIXTRACK_OPEN_ADMIN") == "true",
		"without a login: show the Redis statistics to everyone; the default can be set with NIXTRACK_OPEN_ADMIN=true")
	flag.Parse()
	if *health {
		// For a container healthcheck: the image has no shell and no curl.
		if err := web.CheckHealth(*addr); err != nil {
			fmt.Fprintln(os.Stderr, "unhealthy:", err)
			os.Exit(1)
		}
		return
	}
	if *pkg != "" && !track.ValidName(*pkg) {
		slog.Error("invalid package name", "pkg", *pkg)
		os.Exit(1)
	}
	t, err := track.New(track.Config{Token: os.Getenv("GITHUB_TOKEN")})
	if err != nil {
		slog.Error("cannot create GitHub client", "err", err)
		os.Exit(1)
	}
	rs, err := store.FromEnv()
	if err != nil {
		slog.Error("invalid Redis configuration", "err", err)
		os.Exit(1)
	}
	if rs != nil {
		t.UseRedis(rs)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := rs.Ping(ctx); err != nil {
			// Not fatal: an outage later is tolerated too.
			slog.Warn("Redis is not reachable, starting without the shared cache for now", "err", err)
		}
		cancel()
	}
	admins := &login.Admins{Names: login.AdminsFromEnv(), Open: *openAdmin}
	hasLogin := os.Getenv("GITHUB_CLIENT_ID") != "" || os.Getenv("OIDC_ISSUER") != ""
	if err := login.CheckAdmins(len(admins.Names) > 0, admins.Open, hasLogin); err != nil {
		slog.Error("invalid admin configuration", "err", err)
		os.Exit(1)
	}
	srv := web.New(t, admins)
	h := srv.Routes(*pkg)
	gc, err := login.GitHubFromEnv()
	if err != nil {
		slog.Error("invalid GitHub login configuration", "err", err)
		os.Exit(1)
	}
	oc, err := login.OIDCFromEnv()
	if err != nil {
		slog.Error("invalid OIDC configuration", "err", err)
		os.Exit(1)
	}
	if gc != nil {
		gl, err := login.NewGitHub(gc, endpoints.GitHub, t.HTTP, t.GitHubOptions, admins)
		if err != nil {
			slog.Error("cannot set up GitHub login", "err", err)
			os.Exit(1)
		}
		gl.Required = oc == nil // with OIDC, that login is the gate
		h = gl.Wrap(h)
	}
	if oc != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		au, err := login.NewOIDC(ctx, oc, t.HTTP)
		cancel()
		if err != nil {
			slog.Error("cannot set up OIDC login", "err", err)
			os.Exit(1)
		}
		h = au.Wrap(h)
	}
	go func() {
		for range time.Tick(10 * time.Minute) {
			t.Sweep(time.Now())
		}
	}()
	if rs != nil {
		go t.SampleLoop(context.Background())
	}
	slog.Info("nixtrack listening", "url", "http://"+*addr, "defaultPackage", *pkg, "githubToken", t.HasToken,
		"oidc", oc != nil, "githubLogin", gc != nil, "redis", rs != nil, "admins", len(admins.Names), "openAdmin", admins.Open)
	server := &http.Server{
		Addr: *addr, Handler: web.Secure(srv.Probes(h)), MaxHeaderBytes: 64 << 10,
		ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 15 * time.Second,
		WriteTimeout: 2 * time.Minute, // a first load waits for many upstream calls
		IdleTimeout:  2 * time.Minute,
	}
	slog.Error("server stopped", "err", server.ListenAndServe())
	os.Exit(1)
}
