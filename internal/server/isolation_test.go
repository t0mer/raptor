package server

import (
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/t0mer/raptor/internal/actions"
	"github.com/t0mer/raptor/internal/auth"
	"github.com/t0mer/raptor/internal/capture"
	"github.com/t0mer/raptor/internal/config"
	"github.com/t0mer/raptor/internal/netguard"
	"github.com/t0mer/raptor/internal/schedules"
	"github.com/t0mer/raptor/internal/sse"
	"github.com/t0mer/raptor/internal/store"
)

// newAuthServer builds a require-auth server for isolation tests.
func newAuthServer(t *testing.T) (*httptest.Server, *store.Store) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "iso.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { st.Close() })

	cfg := config.Defaults()
	cfg.BaseURL = "http://example.test"
	cfg.RequireAuth = true
	hub := sse.NewHub()
	capturer := capture.New(st, cfg.BaseURL, capture.WithPublisher(hub))
	svc := actions.NewService(actions.New(), st)
	runner := schedules.New(st, svc)
	srv := New(cfg, st, capturer, hub, svc, runner, netguard.New(nil, nil, true), auth.NewService(st))

	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts, st
}

// client returns an http.Client with its own cookie jar (one logical user).
func newClient(t *testing.T) *http.Client {
	t.Helper()
	jar, _ := cookiejar.New(nil)
	return &http.Client{Jar: jar}
}

func postJSON(t *testing.T, c *http.Client, url, body string) *http.Response {
	t.Helper()
	res, err := c.Post(url, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	return res
}

func createToken(t *testing.T, c *http.Client, base string) string {
	t.Helper()
	res := postJSON(t, c, base+"/api/v1/tokens", `{}`)
	defer res.Body.Close()
	if res.StatusCode != 201 {
		t.Fatalf("create token status = %d", res.StatusCode)
	}
	var tok struct {
		UUID string `json:"uuid"`
	}
	json.NewDecoder(res.Body).Decode(&tok)
	return tok.UUID
}

// TestOwnerCookieCannotImpersonateUser verifies the IDOR guard: a client cannot
// set the anonymous owner cookie to a registered user's id to claim their URLs.
func TestOwnerCookieCannotImpersonateUser(t *testing.T) {
	ts := newTestServer(t) // default (anonymous-capable) mode
	base := ts.URL

	admin := newClient(t)
	r := postJSON(t, admin, base+"/api/v1/auth/register", `{"email":"admin@x.com","password":"supersecret"}`)
	r.Body.Close()
	r = postJSON(t, admin, base+"/api/v1/users", `{"email":"alice@x.com","password":"supersecret","role":"user"}`)
	var alice struct {
		ID string `json:"id"`
	}
	json.NewDecoder(r.Body).Decode(&alice)
	r.Body.Close()
	if alice.ID == "" {
		t.Fatal("no alice id returned")
	}

	aliceCli := newClient(t)
	lr := postJSON(t, aliceCli, base+"/api/v1/auth/login", `{"email":"alice@x.com","password":"supersecret"}`)
	lr.Body.Close()
	tokA := createToken(t, aliceCli, base)

	// Attacker presents an owner cookie equal to alice's user id (a UUID, no
	// anon- prefix). It must be ignored, not honoured.
	attacker := newClient(t)
	u, _ := url.Parse(base)
	attacker.Jar.SetCookies(u, []*http.Cookie{{Name: auth.OwnerCookie, Value: alice.ID}})

	resList, _ := attacker.Get(base + "/api/v1/tokens")
	var page struct {
		Data []json.RawMessage `json:"data"`
	}
	json.NewDecoder(resList.Body).Decode(&page)
	resList.Body.Close()
	if len(page.Data) != 0 {
		t.Errorf("spoofed owner cookie listed %d tokens, want 0", len(page.Data))
	}
	resGet, _ := attacker.Get(base + "/api/v1/tokens/" + tokA)
	resGet.Body.Close()
	if resGet.StatusCode != http.StatusNotFound {
		t.Errorf("spoofed owner GET = %d, want 404", resGet.StatusCode)
	}
}

func TestPerUserURLIsolation(t *testing.T) {
	ts, _ := newAuthServer(t)
	base := ts.URL

	// Bootstrap the admin and create two regular users.
	admin := newClient(t)
	res := postJSON(t, admin, base+"/api/v1/auth/bootstrap", `{"email":"admin@x.com","password":"supersecret"}`)
	res.Body.Close()
	for _, email := range []string{"alice@x.com", "bob@x.com"} {
		r := postJSON(t, admin, base+"/api/v1/users", `{"email":"`+email+`","password":"supersecret","role":"user"}`)
		if r.StatusCode != 201 {
			t.Fatalf("create %s status = %d", email, r.StatusCode)
		}
		r.Body.Close()
	}

	login := func(c *http.Client, email string) {
		r := postJSON(t, c, base+"/api/v1/auth/login", `{"email":"`+email+`","password":"supersecret"}`)
		if r.StatusCode != 200 {
			t.Fatalf("login %s status = %d", email, r.StatusCode)
		}
		r.Body.Close()
	}

	alice, bob := newClient(t), newClient(t)
	login(alice, "alice@x.com")
	login(bob, "bob@x.com")

	tokA := createToken(t, alice, base)
	tokB := createToken(t, bob, base)

	// Alice lists tokens → only her own.
	lr, _ := alice.Get(base + "/api/v1/tokens")
	var page struct {
		Data []struct {
			UUID string `json:"uuid"`
		} `json:"data"`
	}
	json.NewDecoder(lr.Body).Decode(&page)
	lr.Body.Close()
	if len(page.Data) != 1 || page.Data[0].UUID != tokA {
		t.Fatalf("alice sees %d tokens, want only her own", len(page.Data))
	}

	// Cross-user access is denied (reported as not found).
	checks := []struct {
		c    *http.Client
		path string
	}{
		{alice, "/api/v1/tokens/" + tokB},
		{alice, "/api/v1/tokens/" + tokB + "/requests"},
		{bob, "/api/v1/tokens/" + tokA},
		{bob, "/api/v1/tokens/" + tokA + "/requests"},
	}
	for _, ch := range checks {
		r, _ := ch.c.Get(base + ch.path)
		if r.StatusCode != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404 (cross-user denied)", ch.path, r.StatusCode)
		}
		r.Body.Close()
	}

	// Cross-user delete is denied.
	req, _ := http.NewRequest(http.MethodDelete, base+"/api/v1/tokens/"+tokB, nil)
	dr, _ := alice.Do(req)
	dr.Body.Close()
	if dr.StatusCode != http.StatusNotFound {
		t.Errorf("alice DELETE bob's token = %d, want 404", dr.StatusCode)
	}

	// The capture endpoint stays public — anyone can deliver to the URL.
	cap, err := http.Post(base+"/"+tokB+"/hook", "text/plain", strings.NewReader("hi"))
	if err != nil {
		t.Fatal(err)
	}
	cap.Body.Close()
	if cap.StatusCode != 200 {
		t.Errorf("public capture to bob's URL = %d, want 200", cap.StatusCode)
	}

	// Admin sees all tokens.
	ar, _ := admin.Get(base + "/api/v1/tokens")
	var apage struct {
		Data []json.RawMessage `json:"data"`
	}
	json.NewDecoder(ar.Body).Decode(&apage)
	ar.Body.Close()
	if len(apage.Data) != 2 {
		t.Errorf("admin sees %d tokens, want 2", len(apage.Data))
	}
}

func createSchedule(t *testing.T, c *http.Client, base, body string) string {
	t.Helper()
	res := postJSON(t, c, base+"/api/v1/schedules", body)
	defer res.Body.Close()
	if res.StatusCode != http.StatusCreated {
		t.Fatalf("create schedule status = %d", res.StatusCode)
	}
	var sc struct {
		UUID string `json:"uuid"`
	}
	if err := json.NewDecoder(res.Body).Decode(&sc); err != nil {
		t.Fatalf("decode schedule: %v", err)
	}
	return sc.UUID
}

func TestPerUserScheduleIsolation(t *testing.T) {
	ts, _ := newAuthServer(t)
	base := ts.URL

	// Local dummy webhook target so POST /schedules/{id}/run completes fast.
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(target.Close)

	admin := newClient(t)
	res := postJSON(t, admin, base+"/api/v1/auth/bootstrap", `{"email":"admin@x.com","password":"supersecret"}`)
	res.Body.Close()
	for _, email := range []string{"alice@x.com", "bob@x.com"} {
		r := postJSON(t, admin, base+"/api/v1/users", `{"email":"`+email+`","password":"supersecret","role":"user"}`)
		if r.StatusCode != http.StatusCreated {
			t.Fatalf("create %s status = %d", email, r.StatusCode)
		}
		r.Body.Close()
	}

	login := func(c *http.Client, email string) {
		r := postJSON(t, c, base+"/api/v1/auth/login", `{"email":"`+email+`","password":"supersecret"}`)
		if r.StatusCode != http.StatusOK {
			t.Fatalf("login %s status = %d", email, r.StatusCode)
		}
		r.Body.Close()
	}

	alice, bob := newClient(t), newClient(t)
	login(alice, "alice@x.com")
	login(bob, "bob@x.com")

	tokA := createToken(t, alice, base)
	tokB := createToken(t, bob, base)

	// Alice creates a token-linked schedule; Bob creates a standalone schedule.
	schedA := createSchedule(t, alice, base, `{"name":"alice-hook","cron":"*/5 * * * *","token_id":"`+tokA+`","target_url":"`+target.URL+`"}`)
	schedB := createSchedule(t, bob, base, `{"name":"bob-monitor","cron":"*/5 * * * *","target_url":"`+target.URL+`"}`)

	// Alice lists schedules -> only her own.
	lr, _ := alice.Get(base + "/api/v1/schedules")
	var page struct {
		Data []struct {
			UUID string `json:"uuid"`
		} `json:"data"`
	}
	json.NewDecoder(lr.Body).Decode(&page)
	lr.Body.Close()
	if len(page.Data) != 1 || page.Data[0].UUID != schedA {
		t.Fatalf("alice sees %d schedules, want only %s", len(page.Data), schedA)
	}

	// Cross-user GET, runs, PUT, run-now, and DELETE must return 404.
	for _, path := range []string{
		"/api/v1/schedules/" + schedB,
		"/api/v1/schedules/" + schedB + "/runs",
	} {
		r, _ := alice.Get(base + path)
		r.Body.Close()
		if r.StatusCode != http.StatusNotFound {
			t.Errorf("alice GET %s = %d, want 404", path, r.StatusCode)
		}
	}

	putReq, _ := http.NewRequest(http.MethodPut, base+"/api/v1/schedules/"+schedB, strings.NewReader(`{"name":"tampered"}`))
	putReq.Header.Set("Content-Type", "application/json")
	pr, _ := alice.Do(putReq)
	pr.Body.Close()
	if pr.StatusCode != http.StatusNotFound {
		t.Errorf("alice PUT bob's schedule = %d, want 404", pr.StatusCode)
	}

	runRes := postJSON(t, alice, base+"/api/v1/schedules/"+schedB+"/run", `{}`)
	runRes.Body.Close()
	if runRes.StatusCode != http.StatusNotFound {
		t.Errorf("alice POST run bob's schedule = %d, want 404", runRes.StatusCode)
	}

	delReq, _ := http.NewRequest(http.MethodDelete, base+"/api/v1/schedules/"+schedB, nil)
	dr, _ := alice.Do(delReq)
	dr.Body.Close()
	if dr.StatusCode != http.StatusNotFound {
		t.Errorf("alice DELETE bob's schedule = %d, want 404", dr.StatusCode)
	}

	// Cross-user token_id binding on create or update must be rejected (404).
	badCreate := postJSON(t, alice, base+"/api/v1/schedules", `{"name":"hijack","cron":"*/5 * * * *","token_id":"`+tokB+`","run_actions":true}`)
	badCreate.Body.Close()
	if badCreate.StatusCode != http.StatusNotFound {
		t.Errorf("alice create schedule with bob's token_id = %d, want 404", badCreate.StatusCode)
	}

	badPutReq, _ := http.NewRequest(http.MethodPut, base+"/api/v1/schedules/"+schedA, strings.NewReader(`{"token_id":"`+tokB+`"}`))
	badPutReq.Header.Set("Content-Type", "application/json")
	badPutRes, _ := alice.Do(badPutReq)
	badPutRes.Body.Close()
	if badPutRes.StatusCode != http.StatusNotFound {
		t.Errorf("alice update schedule with bob's token_id = %d, want 404", badPutRes.StatusCode)
	}

	// Owner can still read and trigger their own schedule.
	ownRun := postJSON(t, alice, base+"/api/v1/schedules/"+schedA+"/run", `{}`)
	ownRun.Body.Close()
	if ownRun.StatusCode != http.StatusOK {
		t.Errorf("alice POST run own schedule = %d, want 200", ownRun.StatusCode)
	}

	// Admin sees all schedules and can inspect/delete them.
	ar, _ := admin.Get(base + "/api/v1/schedules")
	var apage struct {
		Data []json.RawMessage `json:"data"`
	}
	json.NewDecoder(ar.Body).Decode(&apage)
	ar.Body.Close()
	if len(apage.Data) != 2 {
		t.Errorf("admin sees %d schedules, want 2", len(apage.Data))
	}

	// Anonymous visitors are isolated from each other and keep their schedules
	// after registering an account.
	openTS := newTestServer(t)
	openBase := openTS.URL
	anon1, anon2 := newClient(t), newClient(t)
	anonSched := createSchedule(t, anon1, openBase, `{"name":"anon-job","cron":"*/5 * * * *","target_url":"`+target.URL+`"}`)

	r2, _ := anon2.Get(openBase + "/api/v1/schedules/" + anonSched)
	r2.Body.Close()
	if r2.StatusCode != http.StatusNotFound {
		t.Errorf("anon2 GET anon1 schedule = %d, want 404", r2.StatusCode)
	}

	reg := postJSON(t, anon1, openBase+"/api/v1/auth/register", `{"email":"migrated@x.com","password":"supersecret"}`)
	reg.Body.Close()
	if reg.StatusCode != http.StatusCreated {
		t.Fatalf("anon1 register status = %d", reg.StatusCode)
	}
	afterReg, _ := anon1.Get(openBase + "/api/v1/schedules/" + anonSched)
	afterReg.Body.Close()
	if afterReg.StatusCode != http.StatusOK {
		t.Errorf("migrated user GET own schedule = %d, want 200", afterReg.StatusCode)
	}
}
