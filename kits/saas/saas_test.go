package saas_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pillar/gostack/adapters/pgtest"
	"github.com/pillar/gostack/adapters/sqlite"
	"github.com/pillar/gostack/core/auth"
	"github.com/pillar/gostack/core/config"
	"github.com/pillar/gostack/core/httpx"
	"github.com/pillar/gostack/kits/saas"
	"github.com/pillar/gostack/modules/billing"
	"github.com/pillar/gostack/modules/jobs"
	"github.com/pillar/gostack/modules/webauth"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) Add(d time.Duration) { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }

type env struct {
	k   *saas.Kit
	q   *jobs.Queue
	b   *billing.Service
	clk *clock
	srv *httptest.Server
}

const day = 24 * time.Hour

func testConfig() config.SaaSConfig {
	c := config.Defaults().SaaS
	c.APIKeyScopes = []string{"web", "agent"}
	c.GracePeriod = 3 * day
	c.RetryInterval = day
	c.Plans = []config.SaaSPlan{
		{ID: "free", Name: "Free", Price: 0, Currency: "USD", Period: "month", Entitlements: map[string]int64{"seats": 3}},
		{ID: "pro", Name: "Pro", Price: 1000, Currency: "USD", Period: "month", Entitlements: map[string]int64{"seats": 20, "sso": 1}},
		{ID: "trial", Name: "Trial", Price: 500, Currency: "USD", Period: "month", TrialDays: 14, Entitlements: map[string]int64{"seats": 10}},
		{ID: "yearly", Name: "Yearly", Price: 10000, Currency: "USD", Period: "year", Entitlements: map[string]int64{"seats": 50}},
		{ID: "trial7", Name: "Trial 7", Price: 700, Currency: "USD", Period: "month", TrialDays: 7, Entitlements: map[string]int64{"seats": 5}},
	}
	return c
}

func newEnv(t *testing.T) *env {
	t.Helper()
	o := sqlite.Options{Path: filepath.Join(t.TempDir(), "app.db"), ReadConnections: 4, Synchronous: "FULL",
		BusyTimeout: time.Second, WALAutocheckpoint: 1000, WriteQueue: 256}
	db := pgtest.Open(t, o)
	clk := &clock{t: time.Date(2026, 1, 31, 10, 0, 0, 0, time.UTC)}
	q := &jobs.Queue{DB: db, Now: clk.Now}
	b := &billing.Service{DB: db, Now: clk.Now}
	wcfg := config.Defaults().Auth.Web
	wcfg.Enabled = true
	wa := &webauth.Module{DB: db, Cfg: wcfg, Now: clk.Now}
	wa.Init()
	k := &saas.Kit{DB: db, Jobs: q, Keys: auth.APIKeys{DB: db}, Billing: b, WebAuth: wa, Cfg: testConfig(), Now: clk.Now,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	mux := http.NewServeMux()
	wa.Routes(mux)
	k.Routes(mux)
	e := &env{k: k, q: q, b: b, clk: clk, srv: httptest.NewServer(mux)}
	t.Cleanup(e.srv.Close)
	return e
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func code(err error) string {
	var he *httpx.Error
	if errors.As(err, &he) {
		return he.Code
	}
	if err == nil {
		return ""
	}
	return "error:" + err.Error()
}

func wantCode(t *testing.T, err error, want string) {
	t.Helper()
	if got := code(err); got != want {
		t.Fatalf("error code %q (%v), want %q", got, err, want)
	}
}

// runJobs processes due renewal jobs.
func (e *env) runJobs(t *testing.T) {
	t.Helper()
	h := e.k.JobHandlers()[saas.JobRenew]
	for i := 0; i < 50; i++ {
		c, err := e.q.Claim(context.Background(), []string{saas.JobRenew}, 30*time.Second)
		must(t, err)
		if c == nil {
			return
		}
		if err := h(context.Background(), c); err != nil {
			must(t, e.q.Nack(context.Background(), c, err))
		} else {
			must(t, e.q.Ack(context.Background(), c))
		}
	}
	t.Fatal("jobs did not drain")
}

// org creates an org owned by "owner" with an admin and a member.
func (e *env) org(t *testing.T, slug string) string {
	t.Helper()
	ctx := context.Background()
	o, err := e.k.CreateOrg(ctx, "owner", "Org "+slug, slug)
	must(t, err)
	for _, u := range []struct{ id, role string }{{"admin", saas.RoleAdmin}, {"member", saas.RoleMember}} {
		_, tok, err := e.k.CreateInvite(ctx, "owner", o.ID, u.id+"@example.com", u.role)
		must(t, err)
		_, err = e.k.AcceptInvite(ctx, u.id, u.id+"@example.com", tok)
		must(t, err)
	}
	return o.ID
}

func TestRoleMatrix(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	org := e.org(t, "acme")

	o, err := e.k.Org(ctx, "member", org)
	must(t, err)
	if o.Role != saas.RoleMember {
		t.Fatalf("role %q", o.Role)
	}
	// Outsiders see nothing (404, not 403).
	_, err = e.k.Org(ctx, "outsider", org)
	wantCode(t, err, "not_found")
	_, err = e.k.Members(ctx, "outsider", org)
	wantCode(t, err, "not_found")

	// Members read but do not manage.
	ms, err := e.k.Members(ctx, "member", org)
	must(t, err)
	if len(ms) != 3 {
		t.Fatalf("members %v", ms)
	}
	_, err = e.k.RenameOrg(ctx, "member", org, "x")
	wantCode(t, err, "forbidden")
	_, _, err = e.k.CreateInvite(ctx, "member", org, "z@example.com", saas.RoleMember)
	wantCode(t, err, "forbidden")
	_, _, err = e.k.CreateAPIKey(ctx, "member", org, "k", []string{"web"}, 0)
	wantCode(t, err, "forbidden")
	_, err = e.k.Audit(ctx, "member", org, 0, 0)
	wantCode(t, err, "forbidden")
	_, err = e.k.Subscribe(ctx, "member", org, "free")
	wantCode(t, err, "forbidden")
	_, err = e.k.SetRole(ctx, "member", org, "member", saas.RoleAdmin)
	wantCode(t, err, "forbidden")

	// Admins manage members and admins but not owners.
	_, err = e.k.RenameOrg(ctx, "admin", org, "Acme Inc")
	must(t, err)
	_, err = e.k.SetRole(ctx, "admin", org, "member", saas.RoleOwner)
	wantCode(t, err, "forbidden")
	_, err = e.k.SetRole(ctx, "admin", org, "owner", saas.RoleMember)
	wantCode(t, err, "forbidden")
	wantCode(t, e.k.RemoveMember(ctx, "admin", org, "owner"), "forbidden")
	_, _, err = e.k.CreateInvite(ctx, "admin", org, "boss@example.com", saas.RoleOwner)
	wantCode(t, err, "forbidden")
	m, err := e.k.SetRole(ctx, "admin", org, "member", saas.RoleAdmin)
	must(t, err)
	if m.Role != saas.RoleAdmin {
		t.Fatalf("role %v", m)
	}
	_, err = e.k.SetRole(ctx, "admin", org, "member", saas.RoleMember)
	must(t, err)

	// Owners grant owner; the last owner cannot be demoted, removed or leave.
	_, err = e.k.SetRole(ctx, "owner", org, "owner", saas.RoleAdmin)
	wantCode(t, err, "last_owner")
	wantCode(t, e.k.RemoveMember(ctx, "owner", org, "owner"), "last_owner")
	_, err = e.k.SetRole(ctx, "owner", org, "admin", saas.RoleOwner)
	must(t, err)
	must(t, e.k.RemoveMember(ctx, "owner", org, "owner")) // leave: another owner remains
	_, err = e.k.Org(ctx, "owner", org)
	wantCode(t, err, "not_found")

	// Members may leave; admins remove members.
	must(t, e.k.RemoveMember(ctx, "member", org, "member"))
	wantCode(t, e.k.RemoveMember(ctx, "admin", org, "member"), "not_found")
	_, err = e.k.SetRole(ctx, "admin", org, "admin", "superuser")
	wantCode(t, err, "invalid_request")
}

// Two owners demoting each other / leaving concurrently never leave the org
// without an owner.
func TestLastOwnerUnderConcurrency(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	for round := 0; round < 8; round++ {
		o, err := e.k.CreateOrg(ctx, "owner", "Org", "org-"+string(rune('a'+round)))
		must(t, err)
		_, tok, err := e.k.CreateInvite(ctx, "owner", o.ID, "second@example.com", saas.RoleOwner)
		must(t, err)
		_, err = e.k.AcceptInvite(ctx, "second", "Second@Example.com", tok)
		must(t, err)
		var wg sync.WaitGroup
		errs := make([]error, 4)
		ops := []func() error{
			func() error { _, err := e.k.SetRole(ctx, "owner", o.ID, "second", saas.RoleMember); return err },
			func() error { _, err := e.k.SetRole(ctx, "second", o.ID, "owner", saas.RoleMember); return err },
			func() error { return e.k.RemoveMember(ctx, "owner", o.ID, "owner") },
			func() error { return e.k.RemoveMember(ctx, "second", o.ID, "second") },
		}
		for i, op := range ops {
			wg.Add(1)
			go func() { defer wg.Done(); errs[i] = op() }()
		}
		wg.Wait()
		for _, err := range errs {
			if c := code(err); c != "" && c != "last_owner" && c != "forbidden" && c != "not_found" {
				t.Fatalf("unexpected error %v", err)
			}
		}
		var owners int
		must(t, e.k.DB.Read.QueryRowContext(ctx, `SELECT count(*) FROM saas_memberships WHERE org_id=? AND role='owner'`, o.ID).Scan(&owners))
		if owners < 1 {
			t.Fatalf("round %d: org left without owner (errors %v)", round, errs)
		}
	}
}

func TestInvites(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	org := e.org(t, "acme")
	var hooked []string
	e.k.OnInvite = func(_ context.Context, inv saas.Invite, token string) error {
		hooked = append(hooked, inv.Email+" "+token)
		return errors.New("smtp down") // logged only
	}

	inv, tok, err := e.k.CreateInvite(ctx, "admin", org, "  New.User@Example.COM ", "")
	wantCode(t, err, "invalid_request") // empty role is an HTTP default, not a Go API one
	inv, tok, err = e.k.CreateInvite(ctx, "admin", org, "  New.User@Example.COM ", saas.RoleMember)
	must(t, err)
	if inv.Email != "new.user@example.com" || !strings.HasPrefix(tok, "gsi_") || len(hooked) != 1 || !strings.HasSuffix(hooked[0], tok) {
		t.Fatalf("invite %+v token %q hooked %v", inv, tok, hooked)
	}
	// Email mismatch, unknown token.
	_, err = e.k.AcceptInvite(ctx, "u1", "other@example.com", tok)
	wantCode(t, err, "invite_email_mismatch")
	_, err = e.k.AcceptInvite(ctx, "u1", "new.user@example.com", "gsi_nope")
	wantCode(t, err, "not_found")
	// Case-insensitive match, single use.
	o, err := e.k.AcceptInvite(ctx, "u1", "NEW.USER@example.com", tok)
	must(t, err)
	if o.ID != org || o.Role != saas.RoleMember {
		t.Fatalf("joined %+v", o)
	}
	_, err = e.k.AcceptInvite(ctx, "u2", "new.user@example.com", tok)
	wantCode(t, err, "invite_used")

	// Expiry.
	_, tok2, err := e.k.CreateInvite(ctx, "owner", org, "late@example.com", saas.RoleAdmin)
	must(t, err)
	e.clk.Add(e.k.Cfg.InviteTTL)
	_, err = e.k.AcceptInvite(ctx, "late", "late@example.com", tok2)
	wantCode(t, err, "invite_expired")

	// Revocation.
	inv3, tok3, err := e.k.CreateInvite(ctx, "owner", org, "rev@example.com", saas.RoleMember)
	must(t, err)
	must(t, e.k.RevokeInvite(ctx, "admin", org, inv3.ID))
	wantCode(t, e.k.RevokeInvite(ctx, "admin", org, inv3.ID), "not_found")
	_, err = e.k.AcceptInvite(ctx, "rev", "rev@example.com", tok3)
	wantCode(t, err, "invite_revoked")

	// Already a member.
	_, tok4, err := e.k.CreateInvite(ctx, "owner", org, "again@example.com", saas.RoleMember)
	must(t, err)
	_, err = e.k.AcceptInvite(ctx, "u1", "again@example.com", tok4)
	wantCode(t, err, "already_member")

	list, err := e.k.Invites(ctx, "admin", org)
	must(t, err)
	status := map[string]string{}
	for _, v := range list {
		status[v.Email] = v.Status
	}
	if status["new.user@example.com"] != "accepted" || status["late@example.com"] != "expired" || status["rev@example.com"] != "revoked" || status["again@example.com"] != "pending" {
		t.Fatalf("statuses %v", status)
	}
	_, _, err = e.k.CreateInvite(ctx, "admin", org, "not-an-email", saas.RoleMember)
	wantCode(t, err, "invalid_email")
}

func TestTenantIsolationAndAPIKeys(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a := e.org(t, "alpha")
	o2, err := e.k.CreateOrg(ctx, "other", "Beta", "beta")
	must(t, err)
	b := o2.ID
	_, err = e.k.CreateOrg(ctx, "other", "Dup", "beta")
	wantCode(t, err, "slug_taken")

	// Scope allowlist.
	_, _, err = e.k.CreateAPIKey(ctx, "admin", a, "k", []string{"billing"}, 0)
	wantCode(t, err, "scope_not_allowed")
	_, _, err = e.k.CreateAPIKey(ctx, "admin", a, "k", nil, 0)
	wantCode(t, err, "invalid_request")
	key, secret, err := e.k.CreateAPIKey(ctx, "admin", a, "ci", []string{"web", "web"}, time.Hour)
	must(t, err)
	if key.TenantID != a || strings.Join(key.Scopes, ",") != "web" {
		t.Fatalf("key %+v", key)
	}
	v, err := e.k.Keys.Verify(ctx, secret)
	must(t, err)
	if v.TenantID != a || !v.Has("web") || v.Has("billing") {
		t.Fatalf("verified %+v", v)
	}
	_, secretB, err := e.k.CreateAPIKey(ctx, "other", b, "b", []string{"agent"}, 0)
	must(t, err)
	vb, err := e.k.Keys.Verify(ctx, secretB)
	must(t, err)

	// Cross-org access is 404 everywhere.
	_, err = e.k.Org(ctx, "owner", b)
	wantCode(t, err, "not_found")
	_, err = e.k.APIKeys(ctx, "owner", b)
	wantCode(t, err, "not_found")
	wantCode(t, e.k.RevokeAPIKey(ctx, "owner", b, vb.ID), "not_found")
	wantCode(t, e.k.RevokeAPIKey(ctx, "owner", a, vb.ID), "not_found") // b's key via a's org
	_, err = e.k.Subscription(ctx, "owner", b)
	wantCode(t, err, "not_found")
	_, err = e.k.Balances(ctx, "owner", b)
	wantCode(t, err, "not_found")
	_, err = e.k.Audit(ctx, "owner", b, 0, 0)
	wantCode(t, err, "not_found")
	_, _, err = e.k.CreateInvite(ctx, "owner", b, "x@example.com", saas.RoleMember)
	wantCode(t, err, "not_found")

	keys, err := e.k.APIKeys(ctx, "owner", a)
	must(t, err)
	if len(keys) != 1 || keys[0].ID != key.ID {
		t.Fatalf("keys %+v", keys)
	}
	// Revocation is immediate.
	must(t, e.k.RevokeAPIKey(ctx, "admin", a, key.ID))
	_, err = e.k.Keys.Verify(ctx, secret)
	wantCode(t, err, "unauthorized")
	if _, err := e.k.Keys.Verify(ctx, secretB); err != nil {
		t.Fatal("other org's key affected")
	}
	orgs, err := e.k.Orgs(ctx, "owner")
	must(t, err)
	if len(orgs) != 1 || orgs[0].ID != a {
		t.Fatalf("orgs %+v", orgs)
	}
}

func TestOrgLimit(t *testing.T) {
	e := newEnv(t)
	e.k.Cfg.MaxOrgsPerUser = 2
	ctx := context.Background()
	for _, s := range []string{"one", "two"} {
		_, err := e.k.CreateOrg(ctx, "u", "N", s)
		must(t, err)
	}
	_, err := e.k.CreateOrg(ctx, "u", "N", "three")
	wantCode(t, err, "org_limit")
	_, err = e.k.CreateOrg(ctx, "u2", "N", "-bad")
	wantCode(t, err, "invalid_request")
}

func (e *env) balance(t *testing.T, org string) int64 {
	t.Helper()
	a, err := e.b.GetAccount(context.Background(), org, saas.AccountID("USD"))
	must(t, err)
	return a.Available
}

func (e *env) debits(t *testing.T, org string) int {
	t.Helper()
	var n int
	must(t, e.k.DB.Read.QueryRowContext(context.Background(), `SELECT count(*) FROM billing_ledger_entries WHERE tenant_id=? AND type='debit'`, org).Scan(&n))
	return n
}

func (e *env) reconcile(t *testing.T, org string) {
	t.Helper()
	ms, err := e.b.Reconcile(context.Background(), org)
	must(t, err)
	if len(ms) != 0 {
		t.Fatalf("billing mismatches %+v", ms)
	}
}

func TestSubscriptionRenewalLifecycle(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	org := e.org(t, "acme")

	// No funds, no account yet: subscribing to a paid plan fails cleanly.
	_, err := e.k.Subscribe(ctx, "admin", org, "pro")
	wantCode(t, err, "insufficient_funds")
	if _, err := e.k.Subscription(ctx, "admin", org); code(err) != "not_found" {
		t.Fatalf("subscription created without payment: %v", err)
	}
	_, err = e.k.Subscribe(ctx, "admin", org, "nope")
	wantCode(t, err, "not_found")
	_, err = e.k.TopUp(ctx, org, "USD", 2500, "topup-1", "")
	must(t, err)
	s, err := e.k.Subscribe(ctx, "admin", org, "pro")
	must(t, err)
	if s.State != saas.StateActive || s.PeriodN != 1 || e.balance(t, org) != 1500 {
		t.Fatalf("sub %+v balance %d", s, e.balance(t, org))
	}
	// Jan 31 + 1 month is clamped to Feb 28.
	if got := time.UnixMilli(s.PeriodEnd).UTC(); got != time.Date(2026, 2, 28, 10, 0, 0, 0, time.UTC) {
		t.Fatalf("period end %v", got)
	}
	_, err = e.k.Subscribe(ctx, "admin", org, "free")
	wantCode(t, err, "subscription_exists")
	ent, err := e.k.Entitlements(ctx, org)
	must(t, err)
	if ent["seats"] != 20 {
		t.Fatalf("entitlements %v", ent)
	}
	if v, ok, err := e.k.Entitled(ctx, org, "sso"); err != nil || !ok || v != 1 {
		t.Fatalf("entitled sso %d %v %v", v, ok, err)
	}

	// Not due yet: nothing happens.
	e.runJobs(t)
	if e.debits(t, org) != 1 {
		t.Fatal("charged early")
	}
	// Period end: renewal charges once; the anchor keeps the 31st -> Mar 31.
	e.clk.Add(28 * day)
	e.runJobs(t)
	s, err = e.k.Subscription(ctx, "member", org)
	must(t, err)
	if s.State != saas.StateActive || s.PeriodN != 2 || e.balance(t, org) != 500 {
		t.Fatalf("after renewal %+v balance %d", s, e.balance(t, org))
	}
	if got := time.UnixMilli(s.PeriodEnd).UTC(); got != time.Date(2026, 3, 31, 10, 0, 0, 0, time.UTC) {
		t.Fatalf("period end %v", got)
	}

	// Next period: insufficient funds -> past_due, entitlements kept.
	e.clk.Add(31 * day)
	e.runJobs(t)
	s, err = e.k.Subscription(ctx, "member", org)
	must(t, err)
	if s.State != saas.StatePastDue || s.PastDueSince == nil || s.Retries != 1 || s.GraceEndsAt == nil {
		t.Fatalf("expected past_due: %+v", s)
	}
	if _, ok, _ := e.k.Entitled(ctx, org, "sso"); !ok {
		t.Fatal("past_due lost entitlements during grace")
	}
	// A retry a day later still fails; then a top-up recovers on the next retry.
	e.clk.Add(day)
	e.runJobs(t)
	s, _ = e.k.Subscription(ctx, "member", org)
	if s.State != saas.StatePastDue || s.Retries != 2 {
		t.Fatalf("second retry %+v", s)
	}
	_, err = e.k.TopUp(ctx, org, "USD", 1000, "topup-2", "")
	must(t, err)
	e.clk.Add(day)
	e.runJobs(t)
	s, _ = e.k.Subscription(ctx, "member", org)
	if s.State != saas.StateActive || s.PeriodN != 3 || s.PastDueSince != nil || e.balance(t, org) != 500 {
		t.Fatalf("recovered %+v balance %d", s, e.balance(t, org))
	}
	// Period keeps its anchor (Apr 30), not the recovery time.
	if got := time.UnixMilli(s.PeriodEnd).UTC(); got != time.Date(2026, 4, 30, 10, 0, 0, 0, time.UTC) {
		t.Fatalf("period end after recovery %v", got)
	}

	// Next period without funds through the whole grace period -> canceled.
	e.clk.Add(30 * day)
	for i := 0; i < 5; i++ {
		e.runJobs(t)
		e.clk.Add(day)
	}
	s, _ = e.k.Subscription(ctx, "member", org)
	if s.State != saas.StateCanceled || s.CancelReason != saas.ReasonPaymentFailed {
		t.Fatalf("expected canceled: %+v", s)
	}
	ent, _ = e.k.Entitlements(ctx, org)
	if len(ent) != 0 {
		t.Fatalf("canceled entitlements %v", ent)
	}
	if e.debits(t, org) != 3 {
		t.Fatalf("debits %d", e.debits(t, org))
	}
	e.reconcile(t, org)

	// Resubscribe on the free plan: no trial reuse issues, no charge.
	s, err = e.k.Subscribe(ctx, "owner", org, "free")
	must(t, err)
	if s.State != saas.StateActive || s.PlanID != "free" {
		t.Fatalf("free %+v", s)
	}
	e.clk.Add(40 * day)
	e.runJobs(t)
	s, _ = e.k.Subscription(ctx, "member", org)
	if s.State != saas.StateActive || s.PeriodN != 2 || e.debits(t, org) != 3 {
		t.Fatalf("free renewal %+v", s)
	}
}

// A renewal job that runs twice (at-least-once queue) charges once, and the
// ledger reconciles.
func TestRenewalJobRunTwiceChargesOnce(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	org := e.org(t, "acme")
	_, err := e.k.TopUp(ctx, org, "USD", 5000, "t", "")
	must(t, err)
	_, err = e.k.Subscribe(ctx, "owner", org, "pro")
	must(t, err)
	e.clk.Add(31 * day)
	c, err := e.q.Claim(ctx, []string{saas.JobRenew}, time.Minute)
	must(t, err)
	if c == nil {
		t.Fatal("no renewal job")
	}
	h := e.k.JobHandlers()[saas.JobRenew]
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); _ = h(ctx, c) }()
	}
	wg.Wait()
	must(t, h(ctx, c))
	if e.debits(t, org) != 2 || e.balance(t, org) != 3000 {
		t.Fatalf("debits %d balance %d", e.debits(t, org), e.balance(t, org))
	}
	e.reconcile(t, org)
	// The charge used the documented idempotency key.
	s, _ := e.k.Subscription(ctx, "owner", org)
	var n int
	must(t, e.k.DB.Read.QueryRowContext(ctx, `SELECT count(*) FROM billing_ledger_entries WHERE tenant_id=? AND idempotency_key=?`,
		org, "saas-sub:"+s.ID+":2").Scan(&n))
	if n != 1 {
		t.Fatalf("ledger entries with key period 2: %d", n)
	}
}

func TestTrialChangeCancelResume(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	org := e.org(t, "acme")
	s, err := e.k.Subscribe(ctx, "admin", org, "trial")
	must(t, err)
	if s.State != saas.StateTrialing || s.TrialEnd == nil || s.PeriodN != 0 {
		t.Fatalf("trial %+v", s)
	}
	// Changing to a plan with a shorter trial keeps trialing, capped at the
	// new plan's trial length from the trial start; nothing is charged.
	start := s.PeriodStart
	s, err = e.k.ChangePlan(ctx, "admin", org, "trial7")
	must(t, err)
	if s.State != saas.StateTrialing || s.PlanID != "trial7" || e.debits(t, org) != 0 || s.PeriodEnd != start+(7*day).Milliseconds() || *s.TrialEnd != s.PeriodEnd {
		t.Fatalf("trial change %+v", s)
	}
	_, err = e.k.ChangePlan(ctx, "admin", org, "trial7")
	wantCode(t, err, "same_plan")
	_, err = e.k.TopUp(ctx, org, "USD", 20000, "t1", "")
	must(t, err)
	// Shortened trial end: first charge, anchor = trial end.
	e.clk.Add(7 * day)
	e.runJobs(t)
	s, _ = e.k.Subscription(ctx, "admin", org)
	if s.State != saas.StateActive || s.PeriodN != 1 || e.balance(t, org) != 19300 || s.PeriodStart != *s.TrialEnd {
		t.Fatalf("after trial %+v balance %d", s, e.balance(t, org))
	}
	// Immediate change: full price of the new plan, new period from now.
	e.clk.Add(5 * day)
	s, err = e.k.ChangePlan(ctx, "owner", org, "yearly")
	must(t, err)
	if s.PlanID != "yearly" || s.PeriodN != 2 || s.PeriodStart != e.clk.Now().UnixMilli() || e.balance(t, org) != 9300 {
		t.Fatalf("change %+v balance %d", s, e.balance(t, org))
	}
	// Insufficient funds for a change leaves it unchanged.
	_, err = e.k.ChangePlan(ctx, "owner", org, "trial")
	must(t, err) // 500 fits
	_, err = e.k.TopUp(ctx, org, "USD", 1, "t2", "")
	must(t, err)
	before := e.balance(t, org)
	_, err = e.k.ChangePlan(ctx, "owner", org, "yearly")
	wantCode(t, err, "insufficient_funds")
	s, _ = e.k.Subscription(ctx, "owner", org)
	if s.PlanID != "trial" || e.balance(t, org) != before {
		t.Fatalf("failed change mutated %+v", s)
	}
	// A second trial is not granted later (trial used): already checked by state above.

	// Cancel at period end, resume, cancel again; the stale jobs of the
	// changed periods do nothing.
	s, err = e.k.Cancel(ctx, "admin", org)
	must(t, err)
	if !s.CancelAtPeriodEnd || s.State != saas.StateActive {
		t.Fatalf("cancel %+v", s)
	}
	s, err = e.k.Resume(ctx, "admin", org)
	must(t, err)
	if s.CancelAtPeriodEnd {
		t.Fatalf("resume %+v", s)
	}
	_, err = e.k.Resume(ctx, "admin", org)
	wantCode(t, err, "invalid_state")
	_, err = e.k.Cancel(ctx, "admin", org)
	must(t, err)
	debits := e.debits(t, org)
	e.clk.Add(400 * day)
	e.runJobs(t)
	s, _ = e.k.Subscription(ctx, "admin", org)
	if s.State != saas.StateCanceled || s.CancelReason != saas.ReasonCanceled || e.debits(t, org) != debits {
		t.Fatalf("canceled at period end %+v debits %d/%d", s, e.debits(t, org), debits)
	}
	// Resubscribing to a trial plan does not grant a second trial.
	_, err = e.k.TopUp(ctx, org, "USD", 500, "t3", "")
	must(t, err)
	s, err = e.k.Subscribe(ctx, "admin", org, "trial")
	must(t, err)
	if s.State != saas.StateActive {
		t.Fatalf("second trial granted %+v", s)
	}
	e.reconcile(t, org)
}

func TestPastDueCancelIsImmediate(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	org := e.org(t, "acme")
	_, err := e.k.TopUp(ctx, org, "USD", 1000, "t", "")
	must(t, err)
	_, err = e.k.Subscribe(ctx, "admin", org, "pro")
	must(t, err)
	e.clk.Add(30 * day)
	e.runJobs(t)
	s, _ := e.k.Subscription(ctx, "admin", org)
	if s.State != saas.StatePastDue {
		t.Fatalf("%+v", s)
	}
	s, err = e.k.Cancel(ctx, "admin", org)
	must(t, err)
	if s.State != saas.StateCanceled {
		t.Fatalf("%+v", s)
	}
	// Recovering via a plan change from past_due works too (new org).
	org2, err := e.k.CreateOrg(ctx, "owner", "B", "bravo")
	must(t, err)
	_, err = e.k.TopUp(ctx, org2.ID, "USD", 1000, "t", "")
	must(t, err)
	_, err = e.k.Subscribe(ctx, "owner", org2.ID, "pro")
	must(t, err)
	e.clk.Add(31 * day)
	e.runJobs(t)
	s, err = e.k.ChangePlan(ctx, "owner", org2.ID, "free")
	must(t, err)
	if s.State != saas.StateActive || s.PlanID != "free" || s.PastDueSince != nil {
		t.Fatalf("%+v", s)
	}
	e.clk.Add(10 * day)
	e.runJobs(t) // stale past_due retry does nothing
	s, _ = e.k.Subscription(ctx, "owner", org2.ID)
	if s.State != saas.StateActive {
		t.Fatalf("%+v", s)
	}
}

func TestAuditAppendOnly(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	org := e.org(t, "acme")
	entries, err := e.k.Audit(ctx, "owner", org, 0, 0)
	must(t, err)
	if len(entries) < 5 || entries[0].Seq != int64(len(entries)) || entries[len(entries)-1].Action != "org.created" {
		t.Fatalf("entries %+v", entries)
	}
	page, err := e.k.Audit(ctx, "owner", org, 3, 10)
	must(t, err)
	if len(page) != 2 || page[0].Seq != 2 {
		t.Fatalf("page %+v", page)
	}
	if _, err := e.k.DB.Write.ExecContext(ctx, `UPDATE saas_audit SET action='x' WHERE org_id=?`, org); err == nil {
		t.Fatal("audit update allowed")
	}
	if _, err := e.k.DB.Write.ExecContext(ctx, `DELETE FROM saas_audit WHERE org_id=?`, org); err == nil {
		t.Fatal("audit delete allowed")
	}
}

// --- HTTP ---

type client struct {
	t    *testing.T
	e    *env
	c    *http.Client
	csrf string
	id   string
}

type resp struct {
	status int
	m      map[string]any
}

func (r resp) code() string {
	if e, ok := r.m["error"].(map[string]any); ok {
		return e["code"].(string)
	}
	return ""
}

func (c *client) do(method, path, body string, csrf bool) resp {
	c.t.Helper()
	req, _ := http.NewRequest(method, c.e.srv.URL+path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if csrf {
		req.Header.Set("X-CSRF-Token", c.csrf)
	}
	res, err := c.c.Do(req)
	must(c.t, err)
	defer res.Body.Close()
	var m map[string]any
	_ = json.NewDecoder(res.Body).Decode(&m)
	return resp{res.StatusCode, m}
}

func (e *env) signup(t *testing.T, email string) *client {
	t.Helper()
	jar, _ := cookiejar.New(nil)
	c := &client{t: t, e: e, c: &http.Client{Jar: jar}}
	r := c.do("POST", "/v1/auth/signup", `{"email":"`+email+`","password":"correct horse battery"}`, false)
	if r.status != 201 {
		t.Fatalf("signup %d %v", r.status, r.m)
	}
	c.csrf = r.m["csrf_token"].(string)
	c.id = r.m["user"].(map[string]any)["id"].(string)
	return c
}

func TestHTTPFlow(t *testing.T) {
	e := newEnv(t)
	alice := e.signup(t, "alice@example.com")
	bob := e.signup(t, "Bob@Example.com")

	// Session required; CSRF required on mutations.
	anon := &client{t: t, e: e, c: http.DefaultClient}
	if r := anon.do("GET", "/v1/orgs", "", false); r.status != 401 {
		t.Fatalf("anon %d", r.status)
	}
	if r := alice.do("POST", "/v1/orgs", `{"name":"Acme","slug":"acme"}`, false); r.status != 403 || r.code() != "csrf_failed" {
		t.Fatalf("no csrf %d %v", r.status, r.m)
	}
	r := alice.do("POST", "/v1/orgs", `{"name":"Acme","slug":"acme"}`, true)
	if r.status != 201 || r.m["role"] != "owner" {
		t.Fatalf("create %d %v", r.status, r.m)
	}
	org := r.m["id"].(string)

	// Non-member: 404 on every org route.
	for _, p := range []string{"", "/members", "/subscription", "/entitlements", "/plans", "/audit", "/billing", "/invites", "/api-keys"} {
		if r := bob.do("GET", "/v1/orgs/"+org+p, "", false); r.status != 404 {
			t.Fatalf("bob GET %s: %d", p, r.status)
		}
	}
	// Invite bob as admin; he accepts with his (case-different) email.
	r = alice.do("POST", "/v1/orgs/"+org+"/invites", `{"email":"bob@example.com","role":"admin"}`, true)
	if r.status != 201 {
		t.Fatalf("invite %d %v", r.status, r.m)
	}
	tok := r.m["token"].(string)
	if r := alice.do("POST", "/v1/orgs/"+org+"/invites", `{"email":"BOB@example.com"}`, true); r.status != 201 {
		t.Fatalf("second invite %d %v", r.status, r.m) // pending invite; bob not yet a member
	}
	if r := bob.do("POST", "/v1/orgs/invites/accept", `{"token":"`+tok+`"}`, true); r.status != 200 || r.m["role"] != "admin" {
		t.Fatalf("accept %d %v", r.status, r.m)
	}
	// Now bob is a member: inviting his email again is refused.
	if r := alice.do("POST", "/v1/orgs/"+org+"/invites", `{"email":"bob@example.com"}`, true); r.code() != "already_member" {
		t.Fatalf("re-invite %d %v", r.status, r.m)
	}
	r = bob.do("GET", "/v1/orgs/"+org+"/members", "", false)
	ms := r.m["members"].([]any)
	emails := map[string]any{}
	for _, m := range ms {
		emails[m.(map[string]any)["user_id"].(string)] = m.(map[string]any)["email"]
	}
	if len(ms) != 2 || emails[bob.id] != "bob@example.com" || emails[alice.id] != "alice@example.com" {
		t.Fatalf("members %v", r.m)
	}
	// Admin cannot demote the owner; owner cannot leave as last owner.
	if r := bob.do("PATCH", "/v1/orgs/"+org+"/members/"+alice.id, `{"role":"member"}`, true); r.status != 403 {
		t.Fatalf("demote owner %d", r.status)
	}
	if r := alice.do("DELETE", "/v1/orgs/"+org+"/members/"+alice.id, "", true); r.status != 409 || r.code() != "last_owner" {
		t.Fatalf("leave %d %v", r.status, r.m)
	}
	// API keys.
	if r := bob.do("POST", "/v1/orgs/"+org+"/api-keys", `{"name":"ci","scopes":["billing"]}`, true); r.code() != "scope_not_allowed" {
		t.Fatalf("scope %v", r.m)
	}
	r = bob.do("POST", "/v1/orgs/"+org+"/api-keys", `{"name":"ci","scopes":["web"],"ttl_seconds":3600}`, true)
	if r.status != 201 || r.m["key"].(map[string]any)["tenant_id"] != org {
		t.Fatalf("key %d %v", r.status, r.m)
	}
	kid := r.m["key"].(map[string]any)["id"].(string)
	if r := bob.do("DELETE", "/v1/orgs/"+org+"/api-keys/"+kid, "", true); r.status != 204 {
		t.Fatalf("revoke %d", r.status)
	}
	// Plans, subscription, entitlements, billing.
	if r := bob.do("GET", "/v1/orgs/"+org+"/plans", "", false); len(r.m["plans"].([]any)) != 5 {
		t.Fatalf("plans %v", r.m)
	}
	if r := bob.do("GET", "/v1/orgs/"+org+"/subscription", "", false); r.status != 404 {
		t.Fatalf("no sub %d", r.status)
	}
	if r := bob.do("POST", "/v1/orgs/"+org+"/subscription", `{"plan":"pro"}`, true); r.code() != "insufficient_funds" {
		t.Fatalf("unfunded %v", r.m)
	}
	_, err := e.k.TopUp(context.Background(), org, "USD", 1200, "pay-1", "")
	must(t, err)
	if r := bob.do("POST", "/v1/orgs/"+org+"/subscription", `{"plan":"pro"}`, true); r.status != 201 || r.m["state"] != "active" {
		t.Fatalf("subscribe %d %v", r.status, r.m)
	}
	r = bob.do("GET", "/v1/orgs/"+org+"/entitlements", "", false)
	if r.m["plan_id"] != "pro" || r.m["entitlements"].(map[string]any)["seats"] != float64(20) {
		t.Fatalf("entitlements %v", r.m)
	}
	r = bob.do("GET", "/v1/orgs/"+org+"/billing", "", false)
	if a := r.m["accounts"].([]any); len(a) != 1 || a[0].(map[string]any)["available"] != float64(200) {
		t.Fatalf("billing %v", r.m)
	}
	if r := bob.do("POST", "/v1/orgs/"+org+"/subscription/cancel", `{}`, true); r.m["cancel_at_period_end"] != true {
		t.Fatalf("cancel %v", r.m)
	}
	if r := bob.do("POST", "/v1/orgs/"+org+"/subscription/resume", `{}`, true); r.m["cancel_at_period_end"] != false {
		t.Fatalf("resume %v", r.m)
	}
	if r := bob.do("POST", "/v1/orgs/"+org+"/subscription/change", `{"plan":"free"}`, true); r.status != 200 || r.m["plan_id"] != "free" {
		t.Fatalf("change %d %v", r.status, r.m)
	}
	r = alice.do("GET", "/v1/orgs/"+org+"/audit?limit=100", "", false)
	if n := len(r.m["entries"].([]any)); n < 8 {
		t.Fatalf("audit %d %v", n, r.m)
	}
	if r := alice.do("GET", "/v1/orgs/"+org+"/audit?limit=0", "", false); r.status != 400 {
		t.Fatalf("bad limit %d", r.status)
	}
	if r := alice.do("PATCH", "/v1/orgs/"+org, `{"name":"Acme Inc"}`, true); r.m["name"] != "Acme Inc" {
		t.Fatalf("rename %v", r.m)
	}
	// Bob leaves.
	if r := bob.do("DELETE", "/v1/orgs/"+org+"/members/"+bob.id, "", true); r.status != 204 {
		t.Fatalf("leave %d", r.status)
	}
	if r := bob.do("GET", "/v1/orgs", "", false); len(r.m["orgs"].([]any)) != 0 {
		t.Fatalf("orgs after leave %v", r.m)
	}
}
