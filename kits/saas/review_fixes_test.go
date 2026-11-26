package saas_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/pillar/gostack/core/config"
	"github.com/pillar/gostack/kits/saas"
)

func utc(ms int64) time.Time { return time.UnixMilli(ms).UTC() }

// Regression (review #1): a trial that ends unpaid and is paid later from
// past_due gets exactly one plan period, starting at the trial end (monthly
// and yearly). Before the fix the anchor stayed at the subscribe time and the
// first paid period ran to anchor + 2 periods.
func TestTrialPaidLateGetsOnePlanPeriod(t *testing.T) {
	for _, period := range []string{"month", "year"} {
		t.Run(period, func(t *testing.T) {
			e := newEnv(t)
			e.k.Cfg.Plans = append(e.k.Cfg.Plans, config.SaaSPlan{ID: "t-" + period, Name: "T", Price: 800, Currency: "USD",
				Period: period, TrialDays: 14})
			ctx := context.Background()
			org := e.org(t, "acme")
			s, err := e.k.Subscribe(ctx, "owner", org, "t-"+period) // Jan 31 10:00; trial ends Feb 14 10:00
			must(t, err)
			trialEnd := s.PeriodEnd
			if utc(trialEnd) != time.Date(2026, 2, 14, 10, 0, 0, 0, time.UTC) {
				t.Fatalf("trial end %v", utc(trialEnd))
			}
			e.clk.Add(14 * day) // trial over, no funds
			e.runJobs(t)
			s, _ = e.k.Subscription(ctx, "owner", org)
			if s.State != saas.StatePastDue {
				t.Fatalf("want past_due: %+v", s)
			}
			_, err = e.k.TopUp(ctx, org, "USD", 800, "pay", "")
			must(t, err)
			e.clk.Add(day) // next retry pays
			e.runJobs(t)
			s, _ = e.k.Subscription(ctx, "owner", org)
			want := time.Date(2026, 3, 14, 10, 0, 0, 0, time.UTC)
			if period == "year" {
				want = time.Date(2027, 2, 14, 10, 0, 0, 0, time.UTC)
			}
			if s.State != saas.StateActive || s.PeriodN != 1 || s.PeriodStart != trialEnd || utc(s.PeriodEnd) != want {
				t.Fatalf("first paid period %v..%v (%+v), want %v..%v", utc(s.PeriodStart), utc(s.PeriodEnd), s, utc(trialEnd), want)
			}
			// The following renewal keeps the anchor.
			_, err = e.k.TopUp(ctx, org, "USD", 800, "pay2", "")
			must(t, err)
			e.clk.Add(time.Duration(s.PeriodEnd-e.clk.Now().UnixMilli()) * time.Millisecond)
			e.runJobs(t)
			s, _ = e.k.Subscription(ctx, "owner", org)
			want2 := time.Date(2026, 4, 14, 10, 0, 0, 0, time.UTC)
			if period == "year" {
				want2 = time.Date(2028, 2, 14, 10, 0, 0, 0, time.UTC)
			}
			if s.PeriodN != 2 || utc(s.PeriodEnd) != want2 || e.debits(t, org) != 2 {
				t.Fatalf("second period end %v (%+v)", utc(s.PeriodEnd), s)
			}
			e.reconcile(t, org)
		})
	}
}

// Regression (review #2): switching a trial to a plan without trial ends the
// trial and charges the new plan now; a plan whose own trial is already over
// also charges; insufficient funds change nothing.
func TestTrialSwitchToPlanWithoutTrialCharges(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	org := e.org(t, "acme")
	_, err := e.k.Subscribe(ctx, "owner", org, "trial")
	must(t, err)
	_, err = e.k.ChangePlan(ctx, "owner", org, "pro")
	wantCode(t, err, "insufficient_funds")
	s, _ := e.k.Subscription(ctx, "owner", org)
	if s.State != saas.StateTrialing || s.PlanID != "trial" {
		t.Fatalf("failed switch changed state: %+v", s)
	}
	if v, _, _ := e.k.Entitled(ctx, org, "seats"); v != 10 {
		t.Fatalf("entitlements switched without payment: %d", v)
	}
	_, err = e.k.TopUp(ctx, org, "USD", 1500, "t", "")
	must(t, err)
	e.clk.Add(day)
	s, err = e.k.ChangePlan(ctx, "owner", org, "pro")
	must(t, err)
	if s.State != saas.StateActive || s.PlanID != "pro" || s.PeriodN != 1 || s.PeriodStart != e.clk.Now().UnixMilli() || e.balance(t, org) != 500 {
		t.Fatalf("switch %+v balance %d", s, e.balance(t, org))
	}
	// The old trial-end job is stale: nothing more is charged at day 14.
	e.clk.Add(14 * day)
	e.runJobs(t)
	if e.debits(t, org) != 1 {
		t.Fatalf("debits %d", e.debits(t, org))
	}

	// A plan whose trial (7 days from trial start) is already over: charged now.
	org2, err := e.k.CreateOrg(ctx, "owner", "B", "bravo")
	must(t, err)
	_, err = e.k.Subscribe(ctx, "owner", org2.ID, "trial")
	must(t, err)
	_, err = e.k.TopUp(ctx, org2.ID, "USD", 700, "t", "")
	must(t, err)
	e.clk.Add(8 * day)
	s, err = e.k.ChangePlan(ctx, "owner", org2.ID, "trial7")
	must(t, err)
	if s.State != saas.StateActive || s.PeriodN != 1 || e.balance(t, org2.ID) != 0 {
		t.Fatalf("expired-trial switch %+v", s)
	}
	e.reconcile(t, org)
	e.reconcile(t, org2.ID)
}

// Regression (review #3): pending invites of a demoted or removed member are
// revoked in the same transaction, and accept re-checks the inviter's role.
func TestInvitesOfDemotedOrRemovedMembers(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	org := e.org(t, "acme") // owner, admin, member
	_, tok, err := e.k.CreateInvite(ctx, "owner", org, "boss@example.com", saas.RoleOwner)
	must(t, err)
	_, err = e.k.AcceptInvite(ctx, "second", "boss@example.com", tok)
	must(t, err)

	// "second" (owner) creates an owner invite for an alt address and a member invite.
	_, ownerTok, err := e.k.CreateInvite(ctx, "second", org, "alt@example.com", saas.RoleOwner)
	must(t, err)
	_, memberTok, err := e.k.CreateInvite(ctx, "second", org, "friend@example.com", saas.RoleMember)
	must(t, err)
	// Demoted to admin: only the owner invite is revoked.
	_, err = e.k.SetRole(ctx, "owner", org, "second", saas.RoleAdmin)
	must(t, err)
	_, err = e.k.AcceptInvite(ctx, "alt", "alt@example.com", ownerTok)
	wantCode(t, err, "invite_revoked")
	// Removed: the remaining invite is revoked too.
	must(t, e.k.RemoveMember(ctx, "owner", org, "second"))
	_, err = e.k.AcceptInvite(ctx, "friend", "friend@example.com", memberTok)
	wantCode(t, err, "invite_revoked")
	entries, err := e.k.Audit(ctx, "owner", org, 0, 200)
	must(t, err)
	revoked := 0
	for _, a := range entries {
		if a.Action == "invite.revoked" {
			revoked++
		}
	}
	if revoked != 2 {
		t.Fatalf("audited revocations %d", revoked)
	}

	// Accept re-checks the inviter even if the invite row was not revoked
	// (role changed outside SetRole).
	_, tok3, err := e.k.CreateInvite(ctx, "admin", org, "x@example.com", saas.RoleAdmin)
	must(t, err)
	_, err = e.k.DB.Write.ExecContext(ctx, `UPDATE saas_memberships SET role='member' WHERE org_id=? AND user_id='admin'`, org)
	must(t, err)
	_, err = e.k.AcceptInvite(ctx, "x", "x@example.com", tok3)
	wantCode(t, err, "invite_revoked")
	if _, err := e.k.Org(ctx, "x", org); code(err) != "not_found" {
		t.Fatal("rejected invite still joined")
	}
}

// Regression (review #4): a renewal job that went dead is rescheduled by
// Maintain, once per dead job, and the subscription renews.
func TestMaintainReschedulesDeadRenewal(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	org := e.org(t, "acme")
	_, err := e.k.TopUp(ctx, org, "USD", 5000, "t", "")
	must(t, err)
	_, err = e.k.Subscribe(ctx, "owner", org, "pro")
	must(t, err)
	live := func() int {
		var n int
		must(t, e.k.DB.Read.QueryRowContext(ctx, `SELECT count(*) FROM jobs WHERE type=? AND status IN ('pending','retry_wait','running')`, saas.JobRenew).Scan(&n))
		return n
	}
	// Not due / job alive: nothing to do.
	must(t, e.k.Maintain(ctx))
	if live() != 1 {
		t.Fatalf("live jobs %d", live())
	}
	e.clk.Add(31 * day)
	_, err = e.k.DB.Write.ExecContext(ctx, `UPDATE jobs SET status='dead' WHERE type=?`, saas.JobRenew) // e.g. 20 failed attempts
	must(t, err)
	must(t, e.k.Maintain(ctx))
	must(t, e.k.Maintain(ctx)) // idempotent
	if live() != 1 {
		t.Fatalf("rescheduled jobs %d", live())
	}
	e.runJobs(t)
	s, _ := e.k.Subscription(ctx, "owner", org)
	if s.State != saas.StateActive || s.PeriodN != 2 || e.debits(t, org) != 2 {
		t.Fatalf("after sweep %+v", s)
	}
	// The next job dies as well: a second sweep key is used.
	e.clk.Add(31 * day)
	_, err = e.k.DB.Write.ExecContext(ctx, `UPDATE jobs SET status='dead' WHERE type=? AND status='pending'`, saas.JobRenew)
	must(t, err)
	must(t, e.k.Maintain(ctx))
	e.runJobs(t)
	s, _ = e.k.Subscription(ctx, "owner", org)
	if s.PeriodN != 3 || e.debits(t, org) != 3 {
		t.Fatalf("second sweep %+v", s)
	}
	e.reconcile(t, org)
}

// Regression (review #5): OPTIONS /v1/orgs (no trailing slash) is a preflight,
// not a 307 redirect.
func TestPreflightOrgsRoot(t *testing.T) {
	e := newEnv(t)
	e.k.WebAuth.Cfg.AllowedOrigins = []string{"https://app.example.com"}
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	for _, p := range []string{"/v1/orgs", "/v1/orgs/x/members"} {
		req, _ := http.NewRequest("OPTIONS", e.srv.URL+p, nil)
		req.Header.Set("Origin", "https://app.example.com")
		req.Header.Set("Access-Control-Request-Method", "POST")
		res, err := c.Do(req)
		must(t, err)
		res.Body.Close()
		if res.StatusCode != http.StatusNoContent || res.Header.Get("Access-Control-Allow-Origin") != "https://app.example.com" {
			t.Fatalf("OPTIONS %s: %d %v", p, res.StatusCode, res.Header)
		}
	}
}
