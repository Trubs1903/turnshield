package server

import (
	"net/http"
	"time"

	"github.com/local/turnshield/internal/config"
)

// adminAuthorized accepts the admin token only from the Authorization header.
// Query parameters are deliberately rejected: they end up in browser history,
// proxy logs and Referer headers.
func (s *Server) adminAuthorized(r *http.Request) bool {
	cfg := s.cfg()
	if cfg.AdminToken == "" {
		return false
	}
	return config.ConstantTimeEqual(bearer(r), cfg.AdminToken)
}

func ratio(part, total int64) float64 {
	if total <= 0 {
		return 0
	}
	r := float64(part) / float64(total)
	if r > 1 {
		return 1
	}
	return r
}

// handleAdminStats reports policy and live counters without leaking secrets.
func (s *Server) handleAdminStats(w http.ResponseWriter, r *http.Request) {
	if !s.adminAuthorized(r) {
		writeError(w, http.StatusUnauthorized, "unauthorized", "admin token required")
		return
	}
	cfg := s.cfg()
	type tenantView struct {
		Name            string           `json:"name"`
		Cap             int              `json:"cap"`
		Hard            int              `json:"hard"`
		Target          int              `json:"target"`
		KeepTurns       int              `json:"keep_turns"`
		RPM             int              `json:"rpm"`
		Requests        int64            `json:"requests"`
		Folds           int64            `json:"folds"`
		FoldedTurns     int64            `json:"folded_turns"`
		Retries         int64            `json:"retries"`
		Errors          int64            `json:"errors"`
		TranscriptChars int64            `json:"transcript_chars"`
		PromptTokens    int64            `json:"prompt_tokens"`
		CachedTokens    int64            `json:"cached_tokens"`
		OutputTokens    int64            `json:"output_tokens"`
		CacheHitRatio   float64          `json:"cache_hit_ratio"`
		Clients         map[string]int64 `json:"clients"`
		UserCap         int              `json:"user_cap"`
		UserHard        int              `json:"user_hard"`
		Keys            []keyHealth      `json:"keys"`
		Latency         struct {
			Prep     LatencySummary `json:"prep"`
			Upstream LatencySummary `json:"upstream"`
			TTFB     LatencySummary `json:"ttfb"`
			Total    LatencySummary `json:"total"`
		} `json:"latency"`
	}
	out := make([]tenantView, 0, len(cfg.Tenants))
	for _, t := range cfg.Tenants {
		st := s.tenantStatsFor(t.Name)
		out = append(out, tenantView{
			Name: t.Name, Cap: t.Policy.Cap, Hard: t.Policy.Hard, Target: t.Policy.Target,
			KeepTurns: t.Policy.KeepTurns, RPM: t.RPM,
			Requests: st.Requests.Load(), Folds: st.Folds.Load(),
			FoldedTurns: st.FoldedTurns.Load(), Retries: st.Retries.Load(),
			Errors: st.Errors.Load(), TranscriptChars: st.TranscriptChars.Load(),
			PromptTokens: st.PromptTokens.Load(), CachedTokens: st.CachedTokens.Load(),
			OutputTokens:  st.OutputTokens.Load(),
			CacheHitRatio: ratio(st.CachedTokens.Load(), st.PromptTokens.Load()),
		})
		out[len(out)-1].Latency.Prep = st.prep.Summary()
		out[len(out)-1].Latency.Upstream = st.upstream.Summary()
		out[len(out)-1].Latency.TTFB = st.ttfb.Summary()
		out[len(out)-1].Latency.Total = st.total.Summary()
		out[len(out)-1].Clients = st.clients.snapshot()
		out[len(out)-1].UserCap = t.Policy.UserCap
		if t.Policy.UserCap > 0 {
			out[len(out)-1].UserHard = t.Policy.UserHard
		}
		out[len(out)-1].Keys = s.poolFor(&cfg.Tenants[len(out)-1]).snapshot(time.Now())
	}
	for _, t := range cfg.Tenants {
		st := s.tenantStatsFor(t.Name)
		for phase, w := range map[string]*latencyWindow{"prep": st.prep, "upstream": st.upstream, "ttfb": st.ttfb, "total": st.total} {
			sum := w.Summary()
			s.metrics.Gauge("turnshield_latency_p50_ms", map[string]string{"tenant": t.Name, "phase": phase}).Store(sum.P50)
			s.metrics.Gauge("turnshield_latency_p95_ms", map[string]string{"tenant": t.Name, "phase": phase}).Store(sum.P95)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"version":  Version,
		"uptime_s": int64(time.Since(s.started).Seconds()),
		"upstream": cfg.Upstream,
		"inflight": s.inflight.Load(),
		"active":   s.activeSnapshot(),
		"lossless": true,
		"tenants":  out,
	})
}

// handleAdminUI serves the dashboard shell. It carries no secret and no data:
// the token is read from the URL fragment (never sent to a server) and every
// fetch uses an Authorization header.
func (s *Server) handleAdminUI(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Content-Security-Policy",
		"default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; connect-src 'self'; img-src data:")
	_, _ = w.Write([]byte(dashboardHTML))
}

const dashboardHTML = `<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>TurnShield</title>
<link rel="icon" href="data:image/svg+xml,%3Csvg xmlns='http://www.w3.org/2000/svg' viewBox='0 0 32 32'%3E%3Crect width='32' height='32' rx='7' fill='%230b0e14'/%3E%3Cpath d='M16 4 L26 7.5 V15.5 C26 21.5 21.7 25.8 16 28 C10.3 25.8 6 21.5 6 15.5 V7.5 Z' fill='none' stroke='%2338bdf8' stroke-width='2' stroke-linejoin='round'/%3E%3Cpath d='M11.5 16 A4.8 4.8 0 1 1 16 20.8' fill='none' stroke='%235eead4' stroke-width='2' stroke-linecap='round'/%3E%3C/svg%3E">
<style>
 :root{color-scheme:dark}
 body{margin:0;font:14px/1.5 ui-sans-serif,system-ui,-apple-system,"Segoe UI",Roboto,sans-serif;background:#0b0e14;color:#e6e9ef}
 header{padding:20px 24px;border-bottom:1px solid #1d2330;display:flex;gap:16px;align-items:baseline;flex-wrap:wrap}
 h1{font-size:16px;margin:0;letter-spacing:.2px}
 h2{font-size:13px;margin:0 0 10px;color:#8b95a7;font-weight:500;text-transform:uppercase;letter-spacing:.04em}
 .muted{color:#8b95a7;font-size:12px}
 main{padding:20px 24px;display:grid;gap:18px}
 .cards{display:grid;grid-template-columns:repeat(auto-fit,minmax(150px,1fr));gap:12px}
 .card{background:#121724;border:1px solid #1d2330;border-radius:10px;padding:14px}
 .card .k{color:#8b95a7;font-size:12px}
 .card .v{font-size:22px;font-variant-numeric:tabular-nums;margin-top:4px}
 table{width:100%;border-collapse:collapse;background:#121724;border:1px solid #1d2330;border-radius:10px;overflow:hidden}
 th,td{padding:10px 12px;text-align:left;border-bottom:1px solid #1d2330;font-variant-numeric:tabular-nums}
 th{color:#8b95a7;font-weight:500;font-size:12px;text-transform:uppercase;letter-spacing:.04em}
 tr:last-child td{border-bottom:0}
 .pill{display:inline-block;padding:1px 8px;border-radius:999px;background:#16321f;color:#63d68a;font-size:11px}
 footer{padding:0 24px 24px;color:#5b6475;font-size:12px}
 #ask{display:none;padding:24px}
 #ask input{width:min(420px,70vw);padding:9px 11px;border-radius:8px;border:1px solid #243043;background:#0e1420;color:#e6e9ef}
 button{padding:9px 14px;border-radius:8px;border:1px solid #243043;background:#16202e;color:#e6e9ef;cursor:pointer}
</style></head>
<body>
<header><h1>TurnShield</h1><span class="pill">lossless</span><span class="muted" id="meta">waiting for data</span></header>
<section id="ask"><p class="muted">Paste the admin token. It stays in this browser tab (URL fragment) and is sent only as an Authorization header.</p>
<input id="tok" type="password" autocomplete="off" placeholder="admin token"><button id="go">open</button></section>
<main id="main">
 <section class="cards" id="cards"></section>
 <section><table><thead><tr>
   <th>tenant</th><th>cap / hard / target</th><th>user cap / hard</th><th>keys</th><th>keep</th><th>requests</th><th>folds</th><th>folded turns</th><th>cache hit</th><th>cached tok</th><th>retries</th><th>errors</th>
 </tr></thead><tbody id="rows"></tbody></table></section>
 <section><h2>Latency (last 200 requests)</h2>
  <table><thead><tr><th>tenant</th><th>phase</th><th>p50</th><th>p95</th><th>max</th><th>samples</th></tr></thead><tbody id="lat"></tbody></table>
  <p class="muted" id="active"></p>
  <p class="muted">prep = shield work, upstream = provider time to headers, ttfb = first streamed byte, total = whole request.</p>
 </section>
</main>
<footer>Auto-refresh 3s · <span id="ts"></span></footer>
<script>
"use strict";
var token = "";
function readToken(){
  var h = location.hash || "";
  var m = h.match(/token=([^&]+)/);
  if (m) { token = decodeURIComponent(m[1]); }
  if (!token) { document.getElementById("ask").style.display = "block"; document.getElementById("main").style.display = "none"; }
}
function setMeta(text){ document.getElementById("meta").textContent = text; }
function cell(text){ var td = document.createElement("td"); td.textContent = String(text); return td; }
function render(d){
  var totals = d.tenants.reduce(function(a,t){
    a.req += t.requests; a.folds += t.folds; a.turns += t.folded_turns; a.err += t.errors;
    a.prompt += t.prompt_tokens; a.cached += t.cached_tokens; return a;
  }, {req:0,folds:0,turns:0,err:0,prompt:0,cached:0});

  setMeta(d.version + " · upstream " + d.upstream + " · up " + d.uptime_s + "s · inflight " + d.inflight);

  var cards = [
    ["requests", totals.req], ["folds", totals.folds], ["turns re-encoded", totals.turns],
    ["cache hit", totals.prompt ? (totals.cached / totals.prompt * 100).toFixed(1) + "%" : "-"],
    ["cached tokens", totals.cached], ["errors", totals.err]
  ];
  var cardBox = document.getElementById("cards");
  cardBox.replaceChildren();
  cards.forEach(function(pair){
    var div = document.createElement("div"); div.className = "card";
    var k = document.createElement("div"); k.className = "k"; k.textContent = pair[0];
    var v = document.createElement("div"); v.className = "v"; v.textContent = String(pair[1]);
    div.appendChild(k); div.appendChild(v); cardBox.appendChild(div);
  });

  var body = document.getElementById("rows");
  body.replaceChildren();
  d.tenants.forEach(function(t){
    var tr = document.createElement("tr");
    tr.appendChild(cell(t.name));
    tr.appendChild(cell(t.cap + " / " + t.hard + " / " + t.target));
    tr.appendChild(cell(t.user_cap ? (t.user_cap + " / " + t.user_hard) : "off"));
    var keys = (t.keys || []);
    var healthy = keys.filter(function(k){ return k.healthy; }).length;
    var parked = keys.filter(function(k){ return !k.healthy; });
    var keyCell = cell(healthy + "/" + keys.length + (parked.length
      ? "  parked " + parked.map(function(k){ return k.fingerprint + " (" + k.reason + ", " + Math.round(k.parked_for_ms/1000) + "s)"; }).join(" ")
      : ""));
    if (parked.length) { keyCell.style.color = "#f0b429"; }
    tr.appendChild(keyCell);
    tr.appendChild(cell(t.keep_turns));
    tr.appendChild(cell(t.requests));
    tr.appendChild(cell(t.folds));
    tr.appendChild(cell(t.folded_turns));
    tr.appendChild(cell((t.cache_hit_ratio * 100).toFixed(1) + "%"));
    tr.appendChild(cell(t.cached_tokens));
    tr.appendChild(cell(t.retries));
    tr.appendChild(cell(t.errors));
    body.appendChild(tr);
  });
  var lat = document.getElementById("lat");
  lat.replaceChildren();
  d.tenants.forEach(function(t){
    var L = t.latency || {};
    ["prep","upstream","ttfb","total"].forEach(function(phase){
      var s2 = L[phase] || {p50_ms:0,p95_ms:0,max_ms:0,samples:0};
      var tr = document.createElement("tr");
      tr.appendChild(cell(t.name));
      tr.appendChild(cell(phase));
      tr.appendChild(cell(s2.p50_ms + " ms"));
      tr.appendChild(cell(s2.p95_ms + " ms"));
      tr.appendChild(cell(s2.max_ms + " ms"));
      tr.appendChild(cell(s2.samples));
      lat.appendChild(tr);
    });
  });
  var act = document.getElementById("active");
  var list = d.active || [];
  act.textContent = list.length
    ? "in flight: " + list.map(function(a){ return a.tenant + " " + a.path + " " + Math.round(a.age_ms/1000) + "s"; }).join(" · ")
    : "in flight: none";
  document.getElementById("ts").textContent = new Date().toLocaleTimeString();
}
function tick(){
  if (!token) { return; }
  fetch("/admin/stats", { headers: { "Authorization": "Bearer " + token }, cache: "no-store" })
    .then(function(r){ if (!r.ok) { throw new Error("HTTP " + r.status); } return r.json(); })
    .then(function(d){ document.getElementById("ask").style.display = "none"; document.getElementById("main").style.display = "grid"; render(d); })
    .catch(function(e){ setMeta("cannot load stats (" + e.message + ") — check the token"); });
}
readToken();
document.getElementById("go").addEventListener("click", function(){
  var value = document.getElementById("tok").value.trim();
  if (!value) { return; }
  token = value;
  history.replaceState(null, "", "#token=" + encodeURIComponent(value));
  document.getElementById("ask").style.display = "none";
  document.getElementById("main").style.display = "grid";
  tick();
});
document.getElementById("tok").addEventListener("keydown", function(ev){ if (ev.key === "Enter") { document.getElementById("go").click(); } });
tick();
setInterval(tick, 3000);
</script>
</body></html>`
