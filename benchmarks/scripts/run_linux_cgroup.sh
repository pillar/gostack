#!/usr/bin/env bash
# GoStack light benchmark on a shared Linux host, emulating 1C1G with cgroups.
# Server: systemd transient unit, CPUQuota=100%, MemoryMax=1G, GOMAXPROCS=1.
# Load generator: CPUQuota=${CLIENT_CPU_QUOTA:-100%} scope (at 70% it was throttled at 1000 RPS
# and its schedule lag dominated p99). Short runs at PRD target rates only.
# Run as root from the directory holding example, gsapp, gsseed, gsload, fsyncprobe,
# bench.yaml and bench-general.yaml (cross-compiled linux binaries); results land in ./out.
#
#   SUITE=game|general|maas|saas|all (default all = every suite in this order)
#     game:    GameKit dataset (100k players), PRD §13/§23 game scenarios, long connections,
#              economy verify + game reconcile (server: example, bench.yaml)
#     general: non-game dataset (gsseed -dataset general), core billing/webauth, WebKit, AgentKit
#              and SaaS-mix scenarios, login + agent saturation, gsseed -dataset general -verify
#              (server: gsapp, bench-general.yaml)
#     maas:    MaaS gateway (server: example, bench-maas.yaml) against the fake upstream gsupstream,
#              which runs in its own unit OUTSIDE the server cgroup (UPSTREAM_CPU_QUOTA, default 100%;
#              it shares the host CPUs with the load generator); 200 concurrent long streams; verify
#     saas:    SaaSKit (server: example, bench-saas.yaml): renewal throughput of 2000 subscriptions
#              due at start, session reads and writes; verify
# Also needs gsupstream, bench-maas.yaml and bench-saas.yaml for those suites.
# Non-interactive; the server and upstream units are stopped on exit (trap).
set -euo pipefail
B=${BENCH_DIR:-/var/lib/gsbench}
SUITE=${SUITE:-all}
case "$SUITE" in game|general|maas|saas|all) ;; *) echo "SUITE must be game, general, maas, saas or all" >&2; exit 2;; esac
want() { [[ "$SUITE" == all || "$SUITE" == "$1" ]]; }
OUT=$B/out
cd "$B"
ulimit -n 65536
mkdir -p "$OUT"
log() { echo "$(date +%H:%M:%S) $*" | tee -a "$OUT/progress.log"; }
hostinfo() { { echo "--- $1"; uptime; free -m | sed -n 2p; docker ps --format '{{.Names}} {{.Status}}'; } >> "$OUT/host_health.log"; }

hostinfo before
log "env (suite $SUITE)"
{ uname -srm; . /etc/os-release; echo "$PRETTY_NAME"; nproc; grep -m1 'model name' /proc/cpuinfo; free -m | sed -n 2p; findmnt -no SOURCE,FSTYPE,OPTIONS -T "$B"; } > "$OUT/env.txt"

log "fsync probe"
./fsyncprobe -dir "$B" -n 2000 > "$OUT/fsync.json"

# start_server <label> [binary] [config]
start_server() {
  local bin=${2:-$B/example} cfg=${3:-bench.yaml}
  systemd-run --quiet --unit gsbench-srv -p CPUQuota=100% -p MemoryMax=1G -p LimitNOFILE=65536 \
    -E GOMAXPROCS=1 -E GOMEMLIMIT=900MiB --working-directory="$B" "$bin" --config "$cfg" serve
  for _ in $(seq 100); do curl -fs http://127.0.0.1:18080/readyz >/dev/null 2>&1 && break; sleep 0.2; done
  PID=$(systemctl show -p MainPID --value gsbench-srv)
  echo "{\"pid\": $PID, \"rss_kib_idle_after_start\": $(ps -o rss= -p "$PID" | xargs)}" > "$OUT/server_idle_$1.json"
}
stop_server() {
  systemctl stop gsbench-srv 2>/dev/null || true
  systemctl reset-failed gsbench-srv 2>/dev/null || true
}
stop_upstream() {
  systemctl stop gsbench-upstream 2>/dev/null || true
  systemctl reset-failed gsbench-upstream 2>/dev/null || true
}
trap 'stop_server; stop_upstream' EXIT
L() { systemd-run --quiet --scope -p CPUQuota=${CLIENT_CPU_QUOTA:-100%} "$B/gsload" -url http://127.0.0.1:18080 -players 100000 -pid "$PID" -state "$B/gsload-state.json" "$@"; }

if want game; then
  log "seed (cgroup 1 CPU / 1G)"
  rm -rf data gsload-state.json
  systemd-run --quiet --wait --pipe --collect --unit gsbench-seed -p CPUQuota=100% -p MemoryMax=1G \
    --working-directory="$B" "$B/gsseed" -config bench.yaml -players 100000 > "$OUT/seed.json"
  du -b data/* > "$OUT/data_after_seed.txt"

  start_server target
  for s in memory config_player pointread mixed9010 fullwrite board save8k economy gamemix; do
    log "scenario $s"
    L -scenario "$s" -warmup 15s -duration 60s -out "$OUT/target_$s.json" || log "scenario $s failed"
    hostinfo "after $s"
  done
  stop_server

  start_server conns
  log "ws idle 3000 x 120s"
  L -scenario ws -conns 3000 -duration 120s -out "$OUT/conns_ws_idle.json" || log "ws idle failed"
  log "ws active 3000, msg every 30s, 120s"
  L -scenario ws -conns 3000 -duration 120s -ws-msg-interval 30s -out "$OUT/conns_ws_active.json" || log "ws active failed"
  log "http idle 3000 x 60s"
  L -scenario idlehttp -conns 3000 -duration 60s -out "$OUT/conns_http_idle.json" || log "http idle failed"
  hostinfo "after conns"
  stop_server

  log "verify economy + reconcile"
  systemd-run --quiet --wait --pipe --collect --unit gsbench-verify -p CPUQuota=100% -p MemoryMax=1G \
    --working-directory="$B" "$B/gsseed" -config bench.yaml -verify > "$OUT/verify_economy.json" || log "verify failed"
  "$B/example" --config bench.yaml --json game reconcile bench > "$OUT/verify_reconcile.json" 2>&1 || log "reconcile reported problems"
  du -b data/* > "$OUT/data_after_run.txt"
fi

if want general; then
  log "general: seed (cgroup 1 CPU / 1G)"
  rm -rf data-general
  systemd-run --quiet --wait --pipe --collect --unit gsbench-seed-general -p CPUQuota=100% -p MemoryMax=1G \
    --working-directory="$B" "$B/gsseed" -config bench-general.yaml -dataset general > "$OUT/seed_general.json"
  du -b data-general/* > "$OUT/data_general_after_seed.txt"

  start_server general "$B/gsapp" bench-general.yaml
  for s in core_apikey_read core_session_me core_billing_full core_login web_public_page web_public_304 web_sitemap web_editor_write web_order_pay agent_runs saas_mix; do
    log "scenario $s"
    L -scenario "$s" -warmup 15s -duration 60s -out "$OUT/target_$s.json" || log "scenario $s failed"
    hostinfo "after $s"
  done
  # Sustainable Argon2id login rate on one core (fine steps) and AgentKit run throughput.
  log "general: login saturation"
  L -scenario core_login -sat -rate 5 -step 1.25 -max-rate 400 -sat-warmup 5s -sat-duration 20s -out "$OUT/sat_core_login.json" || log "login sat failed"
  log "general: agent saturation"
  L -scenario agent_runs -sat -rate 10 -step 1.5 -max-rate 400 -sat-warmup 5s -sat-duration 20s -out "$OUT/sat_agent_runs.json" || log "agent sat failed"
  hostinfo "after general sat"
  stop_server

  log "general: verify (billing reconcile, orders paid exactly once, runs terminal)"
  systemd-run --quiet --wait --pipe --collect --unit gsbench-verify-general -p CPUQuota=100% -p MemoryMax=1G \
    --working-directory="$B" "$B/gsseed" -config bench-general.yaml -dataset general -verify > "$OUT/verify_general.json" || log "general verify reported problems"
  du -b data-general/* > "$OUT/data_general_after_run.txt"
fi

if want maas; then
  log "maas: seed"
  rm -rf data-maas
  systemd-run --quiet --wait --pipe --collect --unit gsbench-seed-maas -p CPUQuota=100% -p MemoryMax=1G \
    --working-directory="$B" "$B/gsseed" -config bench-maas.yaml -dataset maas > "$OUT/seed_maas.json"
  # Fake upstream: not part of the system under test, own unit outside the server cgroup.
  systemd-run --quiet --unit gsbench-upstream -p CPUQuota=${UPSTREAM_CPU_QUOTA:-100%} -p LimitNOFILE=65536 \
    --working-directory="$B" "$B/gsupstream" -listen 127.0.0.1:18091
  for _ in $(seq 50); do curl -fs http://127.0.0.1:18091/healthz >/dev/null 2>&1 && break; sleep 0.2; done
  start_server maas "$B/example" bench-maas.yaml
  for s in maas_models maas_chat maas_stream; do
    log "scenario $s"
    L -scenario "$s" -warmup 15s -duration 60s -out "$OUT/target_$s.json" || log "scenario $s failed"
    hostinfo "after $s"
  done
  log "maas: 200 concurrent long streams (600 x 100ms)"
  L -scenario maas_streams -conns 200 -conn-rate 50 -out "$OUT/streams_maas.json" || log "maas streams failed"
  hostinfo "after maas streams"
  stop_server
  stop_upstream
  log "maas: verify (billing reconcile, usage rows final, usage cost == settled)"
  systemd-run --quiet --wait --pipe --collect --unit gsbench-verify-maas -p CPUQuota=100% -p MemoryMax=1G \
    --working-directory="$B" "$B/gsseed" -config bench-maas.yaml -dataset maas -verify > "$OUT/verify_maas.json" || log "maas verify reported problems"
fi

if want saas; then
  log "saas: seed (2000 renewals due at start)"
  rm -rf data-saas
  systemd-run --quiet --wait --pipe --collect --unit gsbench-seed-saas -p CPUQuota=100% -p MemoryMax=1G \
    --working-directory="$B" "$B/gsseed" -config bench-saas.yaml -dataset saas > "$OUT/seed_saas.json"
  start_server saas "$B/example" bench-saas.yaml
  log "saas: renewal throughput (read-only watcher, client scope)"
  systemd-run --quiet --scope -p CPUQuota=${CLIENT_CPU_QUOTA:-100%} --working-directory="$B" \
    "$B/gsseed" -config bench-saas.yaml -dataset saas -wait-renewals -wait-timeout 10m > "$OUT/renewals_saas.json" || log "renewals incomplete"
  for s in saas_reads saas_writes; do
    log "scenario $s"
    L -scenario "$s" -warmup 15s -duration 60s -out "$OUT/target_$s.json" || log "scenario $s failed"
    hostinfo "after $s"
  done
  stop_server
  log "saas: verify (reconcile, one debit per period, none due)"
  systemd-run --quiet --wait --pipe --collect --unit gsbench-verify-saas -p CPUQuota=100% -p MemoryMax=1G \
    --working-directory="$B" "$B/gsseed" -config bench-saas.yaml -dataset saas -verify > "$OUT/verify_saas.json" || log "saas verify reported problems"
fi
hostinfo after
log "done"
