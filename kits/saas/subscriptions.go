package saas

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strconv"
	"time"

	"github.com/pillar/gostack/core/config"
	"github.com/pillar/gostack/core/httpx"
	"github.com/pillar/gostack/modules/billing"
	"github.com/pillar/gostack/modules/jobs"
)

// Subscription states.
const (
	StateTrialing = "trialing"
	StateActive   = "active"
	StatePastDue  = "past_due"
	StateCanceled = "canceled"
)

// Cancel reasons.
const (
	ReasonCanceled      = "canceled"
	ReasonPaymentFailed = "payment_failed"
	ReasonPlanRemoved   = "plan_removed"
)

const renewMaxAttempts = 20

// Subscription is an org's plan subscription.
type Subscription struct {
	ID                string           `json:"id"`
	OrgID             string           `json:"org_id"`
	PlanID            string           `json:"plan_id"`
	State             string           `json:"state"`
	PeriodN           int64            `json:"period_n"`
	PeriodStart       int64            `json:"period_start"`
	PeriodEnd         int64            `json:"period_end"`
	TrialEnd          *int64           `json:"trial_end,omitempty"`
	CancelAtPeriodEnd bool             `json:"cancel_at_period_end"`
	PastDueSince      *int64           `json:"past_due_since,omitempty"`
	GraceEndsAt       *int64           `json:"grace_ends_at,omitempty"`
	Retries           int64            `json:"retries"`
	CanceledAt        *int64           `json:"canceled_at,omitempty"`
	CancelReason      string           `json:"cancel_reason,omitempty"`
	CreatedAt         int64            `json:"created_at"`
	UpdatedAt         int64            `json:"updated_at"`
	Plan              *config.SaaSPlan `json:"plan,omitempty"`

	anchor, cycle int64
}

const subCols = `id,org_id,plan_id,state,period_n,anchor_at,cycle,period_start,period_end,trial_end,cancel_at_period_end,
	past_due_since,retries,canceled_at,cancel_reason,created_at,updated_at`

func (k *Kit) scanSub(row interface{ Scan(...any) error }) (Subscription, error) {
	var s Subscription
	var cancel int64
	err := row.Scan(&s.ID, &s.OrgID, &s.PlanID, &s.State, &s.PeriodN, &s.anchor, &s.cycle, &s.PeriodStart, &s.PeriodEnd, &s.TrialEnd,
		&cancel, &s.PastDueSince, &s.Retries, &s.CanceledAt, &s.CancelReason, &s.CreatedAt, &s.UpdatedAt)
	s.CancelAtPeriodEnd = cancel != 0
	if p, ok := k.Plan(s.PlanID); ok {
		s.Plan = &p
	}
	if s.State == StatePastDue {
		g := s.PeriodEnd + k.Cfg.GracePeriod.Milliseconds()
		s.GraceEndsAt = &g
	}
	return s, err
}

// Plans returns the configured plans.
func (k *Kit) Plans() []config.SaaSPlan {
	out := make([]config.SaaSPlan, len(k.Cfg.Plans))
	for i, p := range k.Cfg.Plans {
		p.Entitlements = maps.Clone(p.Entitlements)
		if p.Entitlements == nil {
			p.Entitlements = map[string]int64{}
		}
		out[i] = p
	}
	return out
}

// Plan returns a configured plan by id.
func (k *Kit) Plan(id string) (config.SaaSPlan, bool) {
	for _, p := range k.Plans() {
		if p.ID == id {
			return p, true
		}
	}
	return config.SaaSPlan{}, false
}

// AccountID is the billing account (tenant = org id) that subscriptions in
// currency are charged against.
func AccountID(currency string) string { return "saas:" + currency }

// current returns the org's non-canceled subscription (nil when none).
func (k *Kit) current(ctx context.Context, q querier, org string) (*Subscription, error) {
	s, err := k.scanSub(q.QueryRowContext(ctx, `SELECT `+subCols+` FROM saas_subscriptions WHERE org_id=? AND state<>? ORDER BY created_at DESC, id LIMIT 1`,
		org, StateCanceled))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &s, nil
}

// Subscription returns the org's current subscription, or its most recent
// canceled one (any member; 404 when the org never subscribed).
func (k *Kit) Subscription(ctx context.Context, user, org string) (Subscription, error) {
	if _, err := roleOf(ctx, k.DB.Read, org, user); err != nil {
		return Subscription{}, err
	}
	s, err := k.scanSub(k.DB.Read.QueryRowContext(ctx, `SELECT `+subCols+` FROM saas_subscriptions WHERE org_id=?
		ORDER BY CASE WHEN state='canceled' THEN 1 ELSE 0 END, created_at DESC, id LIMIT 1`, org))
	if errors.Is(err, sql.ErrNoRows) {
		return Subscription{}, httpx.NotFound("organization has no subscription")
	}
	return s, err
}

// addPeriods returns anchor + n periods (UTC calendar months or years; the
// day is clamped to the month's last day, so Jan 31 + 1 month = Feb 28/29).
func addPeriods(anchor int64, period string, n int64) int64 {
	t := time.UnixMilli(anchor).UTC()
	y, m, d := t.Date()
	months := int(n)
	if period == "year" {
		months *= 12
	}
	total := int(m) - 1 + months
	ty, tm := y+total/12, time.Month(total%12+1)
	if last := time.Date(ty, tm+1, 0, 0, 0, 0, 0, time.UTC).Day(); d > last {
		d = last
	}
	return time.Date(ty, tm, d, t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), time.UTC).UnixMilli()
}

func chargeKey(sub string, n int64) string { return "saas-sub:" + sub + ":" + strconv.FormatInt(n, 10) }

// unpaid reports whether a DebitTx error means "could not charge" (no funds
// or no account yet); both are detected without a failed statement.
func unpaid(err error) bool {
	var he *httpx.Error
	return errors.As(err, &he) && (he.Code == "insufficient_funds" || he.Code == "not_found")
}

// charge debits plan's price for period n in tx. It returns false when the
// balance is insufficient (the transaction stays usable).
func (k *Kit) charge(ctx context.Context, tx *sql.Tx, org, sub string, n int64, p config.SaaSPlan) (bool, error) {
	if p.Price == 0 {
		return true, nil
	}
	_, err := k.Billing.DebitTx(ctx, tx, org, chargeKey(sub, n), AccountID(p.Currency), p.Price, "subscription "+p.ID+" period "+strconv.FormatInt(n, 10))
	if unpaid(err) {
		return false, nil
	}
	return err == nil, err
}

// ensureAccount creates the org's billing account for currency if missing
// (its own idempotent transaction, so top-ups can target it).
func (k *Kit) ensureAccount(ctx context.Context, org, currency string) error {
	_, err := k.Billing.CreateAccount(ctx, org, "saas-account:"+currency, AccountID(currency), currency)
	var he *httpx.Error
	if errors.As(err, &he) && (he.Code == "account_exists" || he.Code == "idempotency_key_reused") {
		return nil
	}
	return err
}

type renewJob struct {
	Sub     string `json:"sub"`
	N       int64  `json:"n"`
	Retries int64  `json:"r"`
}

// renewKeyPrefix is the dedupe key prefix of every renewal job of sub (the
// sweep uses it to find live jobs).
func renewKeyPrefix(sub string) string { return "renew:" + sub + ":" }

// enqueueRenew schedules a renewal attempt for period n / retry counter. tag
// distinguishes a re-schedule of the same (n, retries) (shortened trial,
// sweep) from the original job.
func (k *Kit) enqueueRenew(ctx context.Context, tx *sql.Tx, org, sub string, n, retries, at int64, tag string) error {
	b, _ := json.Marshal(renewJob{Sub: sub, N: n, Retries: retries})
	key := fmt.Sprintf("%s%d:%d", renewKeyPrefix(sub), n, retries)
	if tag != "" {
		key += ":" + tag
	}
	_, err := k.Jobs.Enqueue(ctx, tx, jobs.Job{TenantID: org, Type: JobRenew, Payload: b, RunAt: time.UnixMilli(at),
		MaxAttempts: renewMaxAttempts, DedupeKey: key})
	return err
}

func errInsufficient() error {
	return httpx.Conflict("insufficient_funds", "the organization's balance does not cover the plan price")
}

// Subscribe starts a subscription (admin or owner). A plan with trial_days
// starts trialing if the org never had a trial; otherwise the first period is
// charged at once (409 insufficient_funds leaves nothing changed).
func (k *Kit) Subscribe(ctx context.Context, user, org, planID string) (Subscription, error) {
	p, ok := k.Plan(planID)
	if !ok {
		return Subscription{}, httpx.NotFound("plan not found")
	}
	if _, err := require(ctx, k.DB.Read, org, user, RoleAdmin); err != nil {
		return Subscription{}, err
	}
	if p.Price > 0 {
		if err := k.ensureAccount(ctx, org, p.Currency); err != nil {
			return Subscription{}, err
		}
	}
	id := httpx.RandomID("sub_")
	err := k.DB.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := require(ctx, tx, org, user, RoleAdmin); err != nil {
			return err
		}
		now := k.now().UnixMilli()
		if err := touchOrg(ctx, tx, org, now); err != nil {
			return err
		}
		cur, err := k.current(ctx, tx, org)
		if err != nil {
			return err
		}
		if cur != nil {
			return httpx.Conflict("subscription_exists", "organization already has a subscription; change its plan instead")
		}
		var trials int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM saas_subscriptions WHERE org_id=? AND trial_end IS NOT NULL`, org).Scan(&trials); err != nil {
			return err
		}
		state, n, end := StateActive, int64(1), addPeriods(now, p.Period, 1)
		var trialEnd any
		if p.TrialDays > 0 && trials == 0 {
			state, n, end = StateTrialing, 0, now+int64(p.TrialDays)*24*int64(time.Hour/time.Millisecond)
			trialEnd = end
		} else {
			ok, err := k.charge(ctx, tx, org, id, n, p)
			if err != nil {
				return err
			}
			if !ok {
				return errInsufficient()
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO saas_subscriptions(id,org_id,plan_id,state,period_n,anchor_at,cycle,period_start,period_end,trial_end,created_at,updated_at)
			VALUES(?,?,?,?,?,?,0,?,?,?,?,?)`, id, org, p.ID, state, n, now, now, end, trialEnd, now, now); err != nil {
			return err
		}
		if err := k.enqueueRenew(ctx, tx, org, id, n, 0, end, ""); err != nil {
			return err
		}
		return audit(ctx, tx, org, userActor(user), "subscription.created", id, map[string]any{"plan": p.ID, "state": state, "amount": chargedAmount(state, p)}, now)
	})
	if err != nil {
		return Subscription{}, err
	}
	return k.Subscription(ctx, user, org)
}

func chargedAmount(state string, p config.SaaSPlan) int64 {
	if state == StateTrialing {
		return 0
	}
	return p.Price
}

// ChangePlan switches the current subscription to another plan at once
// (admin or owner). While trialing and the new plan has a trial, the trial
// continues with end = min(current trial end, trial start + new trial_days)
// and nothing is charged. Otherwise (including a trial switching to a plan
// without trial, or whose trial would already be over) the trial ends, a new
// period starts now and the new plan's full price is charged
// (no proration: unused time of the old period is not credited). 409
// insufficient_funds leaves the subscription unchanged.
func (k *Kit) ChangePlan(ctx context.Context, user, org, planID string) (Subscription, error) {
	p, ok := k.Plan(planID)
	if !ok {
		return Subscription{}, httpx.NotFound("plan not found")
	}
	if _, err := require(ctx, k.DB.Read, org, user, RoleAdmin); err != nil {
		return Subscription{}, err
	}
	if p.Price > 0 {
		if err := k.ensureAccount(ctx, org, p.Currency); err != nil {
			return Subscription{}, err
		}
	}
	err := k.DB.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := require(ctx, tx, org, user, RoleAdmin); err != nil {
			return err
		}
		now := k.now().UnixMilli()
		if err := touchOrg(ctx, tx, org, now); err != nil {
			return err
		}
		s, err := k.current(ctx, tx, org)
		if err != nil {
			return err
		}
		if s == nil {
			return httpx.NotFound("organization has no current subscription")
		}
		if s.PlanID == p.ID {
			return httpx.Conflict("same_plan", "subscription is already on this plan")
		}
		detail := map[string]any{"from": s.PlanID, "to": p.ID}
		if s.State == StateTrialing && p.TrialDays > 0 {
			// The trial continues on the new plan, but never longer than the
			// new plan's own trial (counted from the trial start).
			end := min(s.PeriodEnd, s.PeriodStart+int64(p.TrialDays)*int64(24*time.Hour/time.Millisecond))
			if end > now {
				if _, err := tx.ExecContext(ctx, `UPDATE saas_subscriptions SET plan_id=?, period_end=?, trial_end=?, version=version+1, updated_at=? WHERE id=?`,
					p.ID, end, end, now, s.ID); err != nil {
					return err
				}
				if end != s.PeriodEnd {
					if err := k.enqueueRenew(ctx, tx, org, s.ID, s.PeriodN, s.Retries, end, "t"+strconv.FormatInt(end, 10)); err != nil {
						return err
					}
				}
				detail["trial_end"] = end
				return audit(ctx, tx, org, userActor(user), "subscription.plan_changed", s.ID, detail, now)
			}
		}
		// Not trialing, or the new plan has no (remaining) trial: the trial
		// ends and the new plan's first period is charged now.
		n := s.PeriodN + 1
		ok, err := k.charge(ctx, tx, org, s.ID, n, p)
		if err != nil {
			return err
		}
		if !ok {
			return errInsufficient()
		}
		end := addPeriods(now, p.Period, 1)
		if _, err := tx.ExecContext(ctx, `UPDATE saas_subscriptions SET plan_id=?, state=?, period_n=?, anchor_at=?, cycle=0, period_start=?, period_end=?,
			cancel_at_period_end=0, past_due_since=NULL, retries=0, version=version+1, updated_at=? WHERE id=?`,
			p.ID, StateActive, n, now, now, end, now, s.ID); err != nil {
			return err
		}
		if err := k.enqueueRenew(ctx, tx, org, s.ID, n, 0, end, ""); err != nil {
			return err
		}
		detail["amount"] = p.Price
		return audit(ctx, tx, org, userActor(user), "subscription.plan_changed", s.ID, detail, now)
	})
	if err != nil {
		return Subscription{}, err
	}
	return k.Subscription(ctx, user, org)
}

// Cancel schedules cancellation at the end of the current period (admin or
// owner). A past_due subscription is canceled immediately.
func (k *Kit) Cancel(ctx context.Context, user, org string) (Subscription, error) {
	return k.setCancel(ctx, user, org, true)
}

// Resume undoes a scheduled cancellation before the period ends.
func (k *Kit) Resume(ctx context.Context, user, org string) (Subscription, error) {
	return k.setCancel(ctx, user, org, false)
}

func (k *Kit) setCancel(ctx context.Context, user, org string, cancel bool) (Subscription, error) {
	err := k.DB.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := require(ctx, tx, org, user, RoleAdmin); err != nil {
			return err
		}
		now := k.now().UnixMilli()
		if err := touchOrg(ctx, tx, org, now); err != nil {
			return err
		}
		s, err := k.current(ctx, tx, org)
		if err != nil {
			return err
		}
		if s == nil {
			return httpx.NotFound("organization has no current subscription")
		}
		switch {
		case cancel && s.State == StatePastDue:
			return k.endSub(ctx, tx, s, ReasonCanceled, userActor(user), now)
		case cancel:
			if s.CancelAtPeriodEnd {
				return nil
			}
			if _, err := tx.ExecContext(ctx, `UPDATE saas_subscriptions SET cancel_at_period_end=1, version=version+1, updated_at=? WHERE id=?`, now, s.ID); err != nil {
				return err
			}
			return audit(ctx, tx, org, userActor(user), "subscription.cancel_scheduled", s.ID, map[string]any{"at": s.PeriodEnd}, now)
		default:
			if !s.CancelAtPeriodEnd {
				return httpx.Conflict("invalid_state", "subscription is not scheduled for cancellation")
			}
			if _, err := tx.ExecContext(ctx, `UPDATE saas_subscriptions SET cancel_at_period_end=0, version=version+1, updated_at=? WHERE id=?`, now, s.ID); err != nil {
				return err
			}
			return audit(ctx, tx, org, userActor(user), "subscription.resumed", s.ID, nil, now)
		}
	})
	if err != nil {
		return Subscription{}, err
	}
	return k.Subscription(ctx, user, org)
}

func (k *Kit) endSub(ctx context.Context, tx *sql.Tx, s *Subscription, reason, actor string, now int64) error {
	if _, err := tx.ExecContext(ctx, `UPDATE saas_subscriptions SET state=?, canceled_at=?, cancel_reason=?, version=version+1, updated_at=? WHERE id=?`,
		StateCanceled, now, reason, now, s.ID); err != nil {
		return err
	}
	return audit(ctx, tx, s.OrgID, actor, "subscription.canceled", s.ID, map[string]any{"reason": reason}, now)
}

// handleRenew runs at the end of a period (or trial), and at each payment
// retry of a past_due subscription. The charge and the state change commit
// in one transaction; stale jobs (period or retry counter moved on,
// subscription canceled) do nothing, so a repeated job never charges twice.
func (k *Kit) handleRenew(ctx context.Context, c *jobs.Claimed) error {
	var j renewJob
	if err := json.Unmarshal(c.Payload, &j); err != nil {
		return nil
	}
	return k.DB.WriteTx(ctx, func(tx *sql.Tx) error {
		s, err := k.scanSub(tx.QueryRowContext(ctx, `SELECT `+subCols+` FROM saas_subscriptions WHERE id=?`, j.Sub))
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if s.State == StateCanceled || s.PeriodN != j.N || s.Retries != j.Retries {
			return nil // stale
		}
		now := k.now().UnixMilli()
		if now < s.PeriodEnd {
			return fmt.Errorf("saas: subscription %s period %d not due yet", s.ID, s.PeriodN) // early (clock skew): retry later
		}
		if err := touchOrg(ctx, tx, s.OrgID, now); err != nil {
			return err
		}
		if s.CancelAtPeriodEnd {
			return k.endSub(ctx, tx, &s, ReasonCanceled, "system", now)
		}
		p, ok := k.Plan(s.PlanID)
		if !ok {
			return k.endSub(ctx, tx, &s, ReasonPlanRemoved, "system", now)
		}
		n := s.PeriodN + 1
		paid, err := k.charge(ctx, tx, s.OrgID, s.ID, n, p)
		if err != nil {
			return err
		}
		if paid {
			anchor, cycle := s.anchor, s.cycle+1
			if s.PeriodN == 0 {
				// First paid period after a trial (also when it was paid late,
				// from past_due): it starts at the trial end and is exactly one
				// plan period long.
				anchor, cycle = s.PeriodEnd, 0
			}
			start, end := s.PeriodEnd, addPeriods(anchor, p.Period, cycle+1)
			if _, err := tx.ExecContext(ctx, `UPDATE saas_subscriptions SET state=?, period_n=?, anchor_at=?, cycle=?, period_start=?, period_end=?,
				past_due_since=NULL, retries=0, version=version+1, updated_at=? WHERE id=?`, StateActive, n, anchor, cycle, start, end, now, s.ID); err != nil {
				return err
			}
			if err := k.enqueueRenew(ctx, tx, s.OrgID, s.ID, n, 0, end, ""); err != nil {
				return err
			}
			return audit(ctx, tx, s.OrgID, "system", "subscription.renewed", s.ID, map[string]any{"plan": p.ID, "period_n": n, "amount": p.Price}, now)
		}
		graceEnd := s.PeriodEnd + k.Cfg.GracePeriod.Milliseconds()
		if now >= graceEnd {
			if err := audit(ctx, tx, s.OrgID, "system", "subscription.payment_failed", s.ID, map[string]any{"period_n": n, "amount": p.Price, "final": true}, now); err != nil {
				return err
			}
			return k.endSub(ctx, tx, &s, ReasonPaymentFailed, "system", now)
		}
		next := min(now+k.Cfg.RetryInterval.Milliseconds(), graceEnd)
		if _, err := tx.ExecContext(ctx, `UPDATE saas_subscriptions SET state=?, past_due_since=COALESCE(past_due_since, ?), retries=retries+1,
			version=version+1, updated_at=? WHERE id=?`, StatePastDue, s.PeriodEnd, now, s.ID); err != nil {
			return err
		}
		if err := k.enqueueRenew(ctx, tx, s.OrgID, s.ID, s.PeriodN, s.Retries+1, next, ""); err != nil {
			return err
		}
		return audit(ctx, tx, s.OrgID, "system", "subscription.payment_failed", s.ID, map[string]any{"period_n": n, "amount": p.Price, "next_retry_at": next}, now)
	})
}

// sweepBatch bounds the subscriptions one Maintain pass reschedules.
const sweepBatch = 100

// Maintain re-enqueues renewal jobs that were lost: every non-canceled
// subscription always has a live (pending/retry_wait/running) renewal job, so
// one that is due (period_end passed) without such a job had its job end dead
// (e.g. 20 failed attempts during a database outage). The new job runs now
// with the subscription's current period/retry counter (a stale or repeated
// run charges nothing); its dedupe key counts the sub's dead renewal jobs, so
// passes are idempotent until that job dies too. At most sweepBatch per pass.
func (k *Kit) Maintain(ctx context.Context) error {
	now := k.now().UnixMilli()
	rows, err := k.DB.Read.QueryContext(ctx, `SELECT s.id, s.org_id, s.period_n, s.retries FROM saas_subscriptions s
		WHERE s.state<>? AND s.period_end<=?
		AND NOT EXISTS (SELECT 1 FROM jobs j WHERE j.tenant_id=s.org_id AND j.type=? AND j.status IN ('pending','retry_wait','running')
			AND substr(j.dedupe_key, 1, length(s.id)+7)='renew:' || s.id || ':')
		ORDER BY s.period_end, s.id LIMIT ?`, StateCanceled, now, JobRenew, sweepBatch)
	if err != nil {
		return err
	}
	type due struct {
		id, org    string
		n, retries int64
	}
	var list []due
	for rows.Next() {
		var d due
		if err := rows.Scan(&d.id, &d.org, &d.n, &d.retries); err != nil {
			rows.Close()
			return err
		}
		list = append(list, d)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, d := range list {
		err := k.DB.WriteTx(ctx, func(tx *sql.Tx) error {
			var dead int64
			if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM jobs WHERE tenant_id=? AND type=? AND status='dead'
				AND substr(dedupe_key, 1, ?)=?`, d.org, JobRenew, len(renewKeyPrefix(d.id)), renewKeyPrefix(d.id)).Scan(&dead); err != nil {
				return err
			}
			k.log().Warn("saas: renewal job lost; rescheduling", "subscription", d.id, "period_n", d.n, "dead_jobs", dead)
			return k.enqueueRenew(ctx, tx, d.org, d.id, d.n, d.retries, now, "sweep"+strconv.FormatInt(dead, 10))
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// Entitlements returns the entitlements of the org's current plan: the
// plan's map while the subscription is trialing, active or past_due (grace),
// an empty map otherwise. It performs no membership check (server-side use).
func (k *Kit) Entitlements(ctx context.Context, org string) (map[string]int64, error) {
	s, err := k.current(ctx, k.DB.Read, org)
	if err != nil || s == nil || s.Plan == nil {
		return map[string]int64{}, err
	}
	return s.Plan.Entitlements, nil
}

// Entitled returns the value of one entitlement and whether the org has it.
// A database error is returned as such, never as "not entitled".
func (k *Kit) Entitled(ctx context.Context, org, key string) (int64, bool, error) {
	m, err := k.Entitlements(ctx, org)
	if err != nil {
		return 0, false, err
	}
	v, ok := m[key]
	return v, ok, nil
}

// Balances returns the org's subscription billing accounts (admin or owner).
func (k *Kit) Balances(ctx context.Context, user, org string) ([]billing.Account, error) {
	if _, err := require(ctx, k.DB.Read, org, user, RoleAdmin); err != nil {
		return nil, err
	}
	rows, err := k.DB.Read.QueryContext(ctx, `SELECT id FROM billing_accounts WHERE tenant_id=? ORDER BY id LIMIT ?`, org, maxListed)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := []billing.Account{}
	for _, id := range ids {
		a, err := k.Billing.GetAccount(ctx, org, id)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, nil
}

// TopUp credits the org's subscription account in currency (creating it if
// needed). It is a Go API for the application's payment integration (e.g.
// after a provider confirmed a payment); there is no HTTP route for it. key
// makes the credit idempotent (billing semantics).
func (k *Kit) TopUp(ctx context.Context, org, currency string, amount int64, key, note string) (billing.Result, error) {
	var n int
	if err := k.DB.Read.QueryRowContext(ctx, `SELECT count(*) FROM saas_orgs WHERE id=?`, org).Scan(&n); err != nil {
		return billing.Result{}, err
	}
	if n == 0 {
		return billing.Result{}, errOrgNotFound()
	}
	if err := k.ensureAccount(ctx, org, currency); err != nil {
		return billing.Result{}, err
	}
	return k.Billing.Credit(ctx, org, key, AccountID(currency), amount, note)
}
