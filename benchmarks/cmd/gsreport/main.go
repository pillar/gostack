// Command gsreport renders the Markdown tables of docs/BENCHMARK_REPORT.md from
// a results directory written by scripts/run_local.sh.
//
//	gsreport benchmarks/results/2026-11-25
package main

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
)

type summary struct {
	P50  float64 `json:"p50_ms"`
	P95  float64 `json:"p95_ms"`
	P99  float64 `json:"p99_ms"`
	P999 float64 `json:"p999_ms"`
	Max  float64 `json:"max_ms"`
}

type budget struct {
	PRD        string  `json:"prd"`
	TargetRPS  float64 `json:"target_rps"`
	Percentile float64 `json:"percentile"`
	LimitMs    float64 `json:"limit_ms"`
}

type server struct {
	RSSMax  int64   `json:"rss_max_kib"`
	RSSEnd  int64   `json:"rss_end_kib"`
	CPUUtil float64 `json:"cpu_util"`
}

type result struct {
	Scenario    string            `json:"scenario"`
	Budget      budget            `json:"budget"`
	Offered     float64           `json:"offered_rps"`
	Achieved    float64           `json:"achieved_rps"`
	ErrorRate   float64           `json:"error_rate"`
	Errors      int64             `json:"errors"`
	Expected    int64             `json:"expected_rejections"`
	ErrorKinds  map[string]int64  `json:"error_kinds"`
	Samples     map[string]string `json:"error_samples"`
	Latency     summary           `json:"latency_corrected"`
	Service     summary           `json:"latency_service"`
	Lag         summary           `json:"client_schedule_lag"`
	BudgetMs    float64           `json:"budget_measured_ms"`
	Pass        bool              `json:"pass_local"`
	FailReasons []string          `json:"fail_reasons"`
	Server      *server           `json:"server"`
	ReplaysOK   int64             `json:"claim_replays_ok"`
	ReplayBad   int64             `json:"claim_replays_mismatch"`
}

type sat struct {
	Scenario string    `json:"scenario"`
	Budget   budget    `json:"budget"`
	Highest  float64   `json:"highest_passing_rps"`
	Steps    []*result `json:"steps"`
}

type conn struct {
	Scenario   string           `json:"scenario"`
	Desc       string           `json:"description"`
	Target     int              `json:"target_connections"`
	Opened     int64            `json:"opened"`
	OpenErrors map[string]int64 `json:"open_errors"`
	Hold       float64          `json:"hold_s"`
	Alive      int64            `json:"alive_at_end"`
	Connect    summary          `json:"connect_latency"`
	MsgSent    int64            `json:"messages_sent"`
	MsgRTT     *summary         `json:"message_rtt"`
	MsgErrors  int64            `json:"message_errors"`
	Server     *server          `json:"server"`
}

func load(path string, v any) bool {
	b, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	if err := json.Unmarshal(b, v); err != nil {
		log.Fatalf("%s: %v", path, err)
	}
	return true
}

func mib(kib int64) string { return fmt.Sprintf("%.0f", float64(kib)/1024) }

func kinds(m map[string]int64) string {
	var s []string
	for k, v := range m {
		s = append(s, fmt.Sprintf("%s×%d", k, v))
	}
	return strings.Join(s, ", ")
}

var order = []string{"memory", "config_player", "pointread", "mixed9010", "fullwrite", "board", "save8k", "economy", "gamemix",
	// general (non-game) suite
	"core_apikey_read", "core_session_me", "core_billing_full", "core_login", "web_public_page", "web_public_304",
	"web_sitemap", "web_editor_write", "web_order_pay", "agent_runs", "saas_mix",
	// kit suites
	"maas_models", "maas_chat", "maas_stream", "saas_reads", "saas_writes"}

type maasExtra struct {
	Extra struct {
		Maas *struct {
			Upstream float64            `json:"upstream_configured_ms"`
			Overhead map[string]float64 `json:"overhead_ms"`
			Budget   string             `json:"overhead_budget"`
		} `json:"maas"`
	} `json:"extra"`
}

type streamsRes struct {
	Target    int              `json:"target_streams"`
	Completed int64            `json:"completed_ok"`
	MaxOpen   int64            `json:"max_open"`
	Errors    map[string]int64 `json:"errors"`
	Duration  summary          `json:"stream_duration"`
	Upstream  float64          `json:"upstream_configured_ms"`
	Server    *server          `json:"server"`
	Budget    string           `json:"budget"`
	Pass      bool             `json:"pass_local"`
	Fail      []string         `json:"fail_reasons"`
}

type renewRes struct {
	Due     int     `json:"renewals_due"`
	Renewed int     `json:"renewed"`
	Debits  int64   `json:"renewal_debits"`
	Span    float64 `json:"first_to_last_s"`
	Rate    float64 `json:"renewals_per_s"`
	Budget  string  `json:"budget"`
	Pass    bool    `json:"pass_local"`
}

func verdict(pass bool, fail []string) string {
	if pass {
		return "通过"
	}
	return "未通过: " + strings.Join(fail, "; ")
}

type agentExtra struct {
	Extra struct {
		Agent *struct {
			Created  int64   `json:"created_201"`
			Steady   int64   `json:"steady_runs"`
			Lost     int64   `json:"lost"`
			NotOK    int64   `json:"not_succeeded"`
			Dup      int64   `json:"duplicates"`
			Drained  bool    `json:"drained"`
			DrainS   float64 `json:"drain_s"`
			E2E      summary `json:"e2e_created_to_finished"`
			P95      float64 `json:"e2e_p95_ms"`
			Budget   string  `json:"e2e_budget"`
			RunsPerS float64 `json:"runs_per_s_completed"`
		} `json:"agent"`
	} `json:"extra"`
}

func main() {
	if len(os.Args) != 2 {
		log.Fatal("usage: gsreport <results dir>")
	}
	dir := os.Args[1]
	fmt.Println("### 目标速率（预热 + 稳态，开环）")
	fmt.Println()
	fmt.Println("| 场景 | PRD 目标 | 施加/完成 RPS | 预算分位实测 | P50 | P99 | P99.9 | max | 服务延迟 P99 | 错误率 | 服务端 RSS 峰值 MiB | 服务端 CPU | 本机判定 |")
	fmt.Println("|---|---|---|---|---|---|---|---|---|---|---|---|---|")
	for _, s := range order {
		var r result
		if !load(filepath.Join(dir, "target_"+s+".json"), &r) {
			continue
		}
		srv := "-"
		cpu := "-"
		if r.Server != nil {
			srv, cpu = mib(r.Server.RSSMax), fmt.Sprintf("%.0f%%", r.Server.CPUUtil*100)
		}
		verdict := "通过"
		if !r.Pass {
			verdict = "未通过: " + strings.Join(r.FailReasons, "; ")
		}
		fmt.Printf("| %s | %s %.0f RPS P%.0f≤%.0fms | %.0f / %.1f | %.2f ms | %.2f | %.2f | %.2f | %.1f | %.2f | %.4f%% | %s | %s | %s |\n",
			s, r.Budget.PRD, r.Budget.TargetRPS, r.Budget.Percentile*100, r.Budget.LimitMs, r.Offered, r.Achieved, r.BudgetMs,
			r.Latency.P50, r.Latency.P99, r.Latency.P999, r.Latency.Max, r.Service.P99, r.ErrorRate*100, srv, cpu, verdict)
	}
	fmt.Println()
	fmt.Println("### 饱和搜索（每步按 -step 倍增，默认 ×1.5；core_login 为 ×1.25；直到预算分位、错误率或吞吐失败）")
	fmt.Println()
	fmt.Println("| 场景 | 最高通过速率 RPS | 首个失败步 RPS | 失败步实测 | 失败原因 | 失败步错误类型 | 失败步服务端 RSS 峰值 MiB / CPU |")
	fmt.Println("|---|---|---|---|---|---|---|")
	for _, s := range order {
		var r sat
		if !load(filepath.Join(dir, "sat_"+s+".json"), &r) {
			continue
		}
		fail := "-"
		got, why, ek, srv := "-", "-", "-", "-"
		if n := len(r.Steps); n > 0 && !r.Steps[n-1].Pass {
			f := r.Steps[n-1]
			fail = fmt.Sprintf("%.0f", f.Offered)
			got = fmt.Sprintf("完成 %.0f RPS, P%.0f %.1f ms", f.Achieved, r.Budget.Percentile*100, f.BudgetMs)
			why = strings.Join(f.FailReasons, "; ")
			ek = kinds(f.ErrorKinds)
			for k, v := range f.Samples {
				ek += fmt.Sprintf(" (%s: %q)", k, v)
			}
			if f.Server != nil {
				srv = fmt.Sprintf("%s / %.0f%%", mib(f.Server.RSSMax), f.Server.CPUUtil*100)
			}
		}
		fmt.Printf("| %s | %.0f | %s | %s | %s | %s | %s |\n", s, r.Highest, fail, got, why, ek, srv)
	}
	var ax agentExtra
	if load(filepath.Join(dir, "target_agent_runs.json"), &ax) && ax.Extra.Agent != nil {
		a := ax.Extra.Agent
		fmt.Println()
		fmt.Println("### AgentKit 运行端到端（created → succeeded，服务端时间戳）")
		fmt.Println()
		fmt.Println("| 201 创建 | 稳态运行 | 丢失 / 未成功 / 重复 | 排空 | 端到端 P50 / P95 / P99 / max ms | 端到端预算 | 完成吞吐 runs/s |")
		fmt.Println("|---|---|---|---|---|---|---|")
		fmt.Printf("| %d | %d | %d / %d / %d | %v (%.1f s) | %.0f / %.0f / %.0f / %.0f | %s | %.1f |\n", a.Created, a.Steady, a.Lost, a.NotOK, a.Dup,
			a.Drained, a.DrainS, a.E2E.P50, a.P95, a.E2E.P99, a.E2E.Max, a.Budget, a.RunsPerS)
	}
	var hdr bool
	for _, n := range []string{"maas_chat", "maas_stream"} {
		var mx maasExtra
		if !load(filepath.Join(dir, "target_"+n+".json"), &mx) || mx.Extra.Maas == nil {
			continue
		}
		if !hdr {
			hdr = true
			fmt.Println()
			fmt.Println("### MaaS 网关开销（客户端修正延迟 − 假上游配置时间）")
			fmt.Println()
			fmt.Println("| 场景 | 上游配置 ms | 开销 P50 / P95 / P99 / max ms | 预算 |")
			fmt.Println("|---|---|---|---|")
		}
		m := mx.Extra.Maas
		fmt.Printf("| %s | %.0f | %.1f / %.1f / %.1f / %.1f | %s |\n", n, m.Upstream, m.Overhead["p50"], m.Overhead["p95"], m.Overhead["p99"], m.Overhead["max"], m.Budget)
	}
	var sr streamsRes
	if load(filepath.Join(dir, "streams_maas.json"), &sr) {
		srv := "-"
		if sr.Server != nil {
			srv = fmt.Sprintf("%s / %.0f%%", mib(sr.Server.RSSMax), sr.Server.CPUUtil*100)
		}
		fmt.Println()
		fmt.Println("### MaaS 并发长流")
		fmt.Println()
		fmt.Println("| 目标流 | 完成 | 最大同时 | 错误 | 时长 P50 / P99 ms（上游配置） | 服务端 RSS 峰值 MiB / CPU | 判定 |")
		fmt.Println("|---|---|---|---|---|---|---|")
		fmt.Printf("| %d | %d | %d | %s | %.0f / %.0f (%.0f) | %s | %s |\n", sr.Target, sr.Completed, sr.MaxOpen, kinds(sr.Errors),
			sr.Duration.P50, sr.Duration.P99, sr.Upstream, srv, verdict(sr.Pass, sr.Fail))
	}
	var rr renewRes
	if load(filepath.Join(dir, "renewals_saas.json"), &rr) {
		fmt.Println()
		fmt.Println("### SaaS 续费吞吐（启动时到期的订阅，按续费扣款的账本时间戳）")
		fmt.Println()
		fmt.Println("| 到期 | 已续费 | 续费扣款行 | 首末间隔 s | 续费/s | 预算 | 判定 |")
		fmt.Println("|---|---|---|---|---|---|---|")
		fmt.Printf("| %d | %d | %d | %.2f | %.0f | %s | %s |\n", rr.Due, rr.Renewed, rr.Debits, rr.Span, rr.Rate, rr.Budget, verdict(rr.Pass, nil))
	}
	fmt.Println()
	fmt.Println("### 长连接")
	fmt.Println()
	fmt.Println("| 运行 | 目标连接 | 建立 | 保持 s | 结束时存活 | 建连 P99 ms | 消息数 / RTT P99 ms / 错误 | 服务端 RSS 峰值 MiB | 服务端 CPU |")
	fmt.Println("|---|---|---|---|---|---|---|---|---|")
	for _, n := range []string{"conns_ws_idle", "conns_ws_active", "conns_http_idle"} {
		var c conn
		if !load(filepath.Join(dir, n+".json"), &c) {
			continue
		}
		msg := "-"
		if c.MsgRTT != nil {
			msg = fmt.Sprintf("%d / %.2f / %d", c.MsgSent, c.MsgRTT.P99, c.MsgErrors)
		}
		srv, cpu := "-", "-"
		if c.Server != nil {
			srv, cpu = mib(c.Server.RSSMax), fmt.Sprintf("%.1f%%", c.Server.CPUUtil*100)
		}
		fmt.Printf("| %s | %d | %d | %.0f | %d | %.2f | %s | %s | %s |\n", n, c.Target, c.Opened, c.Hold, c.Alive, c.Connect.P99, msg, srv, cpu)
	}
}
