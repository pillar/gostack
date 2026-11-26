package maas

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/pillar/gostack/core/httpx"
)

// UsageRecord is one usage row (the tenant's own requests only).
type UsageRecord struct {
	ID             string `json:"id"`
	KeyID          string `json:"key_id"`
	RequestID      string `json:"request_id"`
	Model          string `json:"model"`
	Kind           string `json:"kind"`
	Stream         bool   `json:"stream"`
	Status         string `json:"status"`
	Estimated      bool   `json:"estimated"`
	Capped         bool   `json:"capped"`
	InputTokens    int64  `json:"input_tokens"`
	OutputTokens   int64  `json:"output_tokens"`
	Currency       string `json:"currency"`
	InputPrice     int64  `json:"input_price_per_mtok"`
	OutputPrice    int64  `json:"output_price_per_mtok"`
	Reserved       int64  `json:"reserved"`
	Cost           int64  `json:"cost"`
	ReservationID  string `json:"reservation_id,omitempty"`
	BillingState   string `json:"billing_state"`
	UpstreamStatus int64  `json:"upstream_status"`
	ErrorCode      string `json:"error_code,omitempty"`
	LatencyMS      int64  `json:"latency_ms"`
	CreatedAt      int64  `json:"created_at"`
	FinishedAt     *int64 `json:"finished_at,omitempty"`
}

// DaySummary aggregates one UTC day, model and currency.
type DaySummary struct {
	Day          string `json:"day"` // YYYY-MM-DD (UTC)
	Model        string `json:"model"`
	Currency     string `json:"currency"`
	Requests     int64  `json:"requests"`
	InputTokens  int64  `json:"input_tokens"`
	OutputTokens int64  `json:"output_tokens"`
	Cost         int64  `json:"cost"`
}

// Filter selects usage rows. From/To are unix milliseconds [From, To).
type Filter struct {
	Model  string
	From   int64
	To     int64
	Before string // usage id cursor (exclusive), Usage only
	Limit  int
}

const maxSummaryRange = 400 * 24 * time.Hour

func parseFilter(r *http.Request, summary bool) (Filter, error) {
	q := r.URL.Query()
	f := Filter{Model: q.Get("model"), Before: q.Get("before")}
	num := func(name string) (int64, error) {
		s := q.Get(name)
		if s == "" {
			return 0, nil
		}
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil || n < 0 {
			return 0, httpx.BadRequest(name + " must be unix milliseconds")
		}
		return n, nil
	}
	var err error
	if f.From, err = num("from"); err != nil {
		return f, err
	}
	if f.To, err = num("to"); err != nil {
		return f, err
	}
	if s := q.Get("limit"); s != "" {
		if f.Limit, err = strconv.Atoi(s); err != nil || f.Limit < 1 || f.Limit > 200 {
			return f, httpx.BadRequest("limit must be within [1,200]")
		}
	}
	if summary {
		if f.To == 0 {
			f.To = time.Now().UnixMilli()
		}
		if f.From == 0 {
			f.From = f.To - (30 * 24 * time.Hour).Milliseconds()
		}
		if f.To-f.From > maxSummaryRange.Milliseconds() {
			return f, httpx.BadRequest("summary range must be at most 400 days")
		}
	}
	if f.To != 0 && f.From >= f.To {
		return f, httpx.BadRequest("from must be before to")
	}
	return f, nil
}

const usageCols = `id,key_id,request_id,model,kind,stream,status,estimated,capped,input_tokens,output_tokens,currency,input_price,output_price,
	reserved,cost,reservation_id,billing_state,upstream_status,error_code,latency_ms,created_at,finished_at`

func scanUsage(s interface{ Scan(...any) error }) (UsageRecord, error) {
	var u UsageRecord
	var stream, est, capped int64
	err := s.Scan(&u.ID, &u.KeyID, &u.RequestID, &u.Model, &u.Kind, &stream, &u.Status, &est, &capped, &u.InputTokens, &u.OutputTokens,
		&u.Currency, &u.InputPrice, &u.OutputPrice, &u.Reserved, &u.Cost, &u.ReservationID, &u.BillingState, &u.UpstreamStatus,
		&u.ErrorCode, &u.LatencyMS, &u.CreatedAt, &u.FinishedAt)
	u.Stream, u.Estimated, u.Capped = stream != 0, est != 0, capped != 0
	return u, err
}

// Get returns one usage row of tenant.
func (k *Kit) Get(ctx context.Context, tenant, id string) (UsageRecord, error) {
	u, err := scanUsage(k.DB.Read.QueryRowContext(ctx, `SELECT `+usageCols+` FROM maas_usage WHERE tenant_id=? AND id=?`, tenant, id))
	if errors.Is(err, sql.ErrNoRows) {
		return u, httpx.NotFound("usage record not found")
	}
	return u, err
}

// Usage lists tenant's rows newest first; next is the cursor for the next
// page ("" when this page is the last).
func (k *Kit) Usage(ctx context.Context, tenant string, f Filter) ([]UsageRecord, string, error) {
	if f.Limit <= 0 || f.Limit > 200 {
		f.Limit = 50
	}
	q := `SELECT ` + usageCols + ` FROM maas_usage WHERE tenant_id=?`
	args := []any{tenant}
	if f.Model != "" {
		q += ` AND model=?`
		args = append(args, f.Model)
	}
	if f.From > 0 {
		q += ` AND created_at>=?`
		args = append(args, f.From)
	}
	if f.To > 0 {
		q += ` AND created_at<?`
		args = append(args, f.To)
	}
	if f.Before != "" {
		c, err := k.Get(ctx, tenant, f.Before)
		if err != nil {
			return nil, "", httpx.BadRequest("unknown cursor")
		}
		q += ` AND (created_at<? OR (created_at=? AND id<?))`
		args = append(args, c.CreatedAt, c.CreatedAt, c.ID)
	}
	q += ` ORDER BY created_at DESC, id DESC LIMIT ?`
	args = append(args, f.Limit)
	rows, err := k.DB.Read.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	out := []UsageRecord{}
	for rows.Next() {
		u, err := scanUsage(rows)
		if err != nil {
			return nil, "", err
		}
		out = append(out, u)
	}
	next := ""
	if len(out) == f.Limit {
		next = out[len(out)-1].ID
	}
	return out, next, rows.Err()
}

// Summary aggregates tenant's rows per UTC day, model and currency in [From, To).
func (k *Kit) Summary(ctx context.Context, tenant string, f Filter) ([]DaySummary, error) {
	q := `SELECT created_at/86400000, model, currency, COUNT(*), COALESCE(SUM(input_tokens),0), COALESCE(SUM(output_tokens),0), COALESCE(SUM(cost),0)
		FROM maas_usage WHERE tenant_id=? AND created_at>=? AND created_at<?`
	args := []any{tenant, f.From, f.To}
	if f.Model != "" {
		q += ` AND model=?`
		args = append(args, f.Model)
	}
	q += ` GROUP BY created_at/86400000, model, currency ORDER BY created_at/86400000, model, currency`
	rows, err := k.DB.Read.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []DaySummary{}
	for rows.Next() {
		var d DaySummary
		var day int64
		if err := rows.Scan(&day, &d.Model, &d.Currency, &d.Requests, &d.InputTokens, &d.OutputTokens, &d.Cost); err != nil {
			return nil, err
		}
		d.Day = time.UnixMilli(day * 86400000).UTC().Format("2006-01-02")
		out = append(out, d)
	}
	return out, rows.Err()
}
