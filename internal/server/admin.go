package server

import (
	"net/http"
	"strings"
	"time"
)

func (s *Server) adminAuthorized(r *http.Request) bool {
	cfg := s.cfg()
	if cfg.AdminToken == "" {
		return false
	}
	if bearer(r) == cfg.AdminToken {
		return true
	}
	// The dashboard is opened in a browser, so it may pass the token in the query.
	return r.URL.Query().Get("token") == cfg.AdminToken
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
		Name            string  `json:"name"`
		Cap             int     `json:"cap"`
		Hard            int     `json:"hard"`
		Target          int     `json:"target"`
		KeepTurns       int     `json:"keep_turns"`
		RPM             int     `json:"rpm"`
		Requests        int64   `json:"requests"`
		Folds           int64   `json:"folds"`
		FoldedTurns     int64   `json:"folded_turns"`
		Retries         int64   `json:"retries"`
		Errors          int64   `json:"errors"`
		TranscriptChars int64   `json:"transcript_chars"`
		PromptTokens    int64   `json:"prompt_tokens"`
		CachedTokens    int64   `json:"cached_tokens"`
		OutputTokens    int64   `json:"output_tokens"`
		CacheHitRatio   float64 `json:"cache_hit_ratio"`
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
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"version":  Version,
		"uptime_s": int64(time.Since(s.started).Seconds()),
		"upstream": cfg.Upstream,
		"inflight": s.inflight.Load(),
		"lossless": true,
		"tenants":  out,
	})
}

// handleAdminUI serves a dependency-free dashboard for operations.
func (s *Server) handleAdminUI(w http.ResponseWriter, r *http.Request) {
	if !s.adminAuthorized(r) {
		writeError(w, http.StatusUnauthorized, "unauthorized", "admin token required (?token=...)")
		return
	}
	token := r.URL.Query().Get("token")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(strings.ReplaceAll(dashboardHTML, "__TOKEN__", token)))
}

const dashboardHTML = `<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>TurnShield</title>
<link rel="icon" href="data:image/svg+xml,%3Csvg xmlns='http://www.w3.org/2000/svg' viewBox='0 0 32 32'%3E%3Crect width='32' height='32' rx='7' fill='%230b0e14'/%3E%3Cpath d='M16 4 L26 7.5 V15.5 C26 21.5 21.7 25.8 16 28 C10.3 25.8 6 21.5 6 15.5 V7.5 Z' fill='none' stroke='%2338bdf8' stroke-width='2' stroke-linejoin='round'/%3E%3Cpath d='M11.5 16 A4.8 4.8 0 1 1 16 20.8' fill='none' stroke='%235eead4' stroke-width='2' stroke-linecap='round'/%3E%3C/svg%3E">
<style>
 :root{color-scheme:dark}
 body{margin:0;font:14px/1.5 ui-sans-serif,system-ui,-apple-system,"Segoe UI",Roboto,sans-serif;background:#0b0e14;color:#e6e9ef}
 header{padding:20px 24px;border-bottom:1px solid #1d2330;display:flex;gap:16px;align-items:baseline}
 h1{font-size:16px;margin:0;letter-spacing:.2px}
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
</style></head>
<body>
<header><h1>TurnShield</h1><span class="pill">lossless</span><span class="muted" id="meta"></span></header>
<main>
 <section class="cards" id="cards"></section>
 <section><table><thead><tr>
   <th>tenant</th><th>cap / hard / target</th><th>keep</th><th>requests</th><th>folds</th><th>folded turns</th><th>cache hit</th><th>cached tok</th><th>retries</th><th>errors</th>
 </tr></thead><tbody id="rows"></tbody></table></section>
</main>
<footer>Auto-refresh 3s · <span id="ts"></span></footer>
<script>
const token = new URLSearchParams(location.search).get("token") || "";
async function tick(){
  const r = await fetch("/admin/stats?token=" + encodeURIComponent(token));
  if(!r.ok){ document.getElementById("meta").textContent = "unauthorized"; return; }
  const d = await r.json();
  const totals = d.tenants.reduce((a,t)=>({req:a.req+t.requests, folds:a.folds+t.folds, turns:a.turns+t.folded_turns, err:a.err+t.errors, prompt:a.prompt+t.prompt_tokens, cached:a.cached+t.cached_tokens}),{req:0,folds:0,turns:0,err:0,prompt:0,cached:0});
  document.getElementById("meta").textContent = d.version + " · upstream " + d.upstream + " · up " + d.uptime_s + "s · inflight " + d.inflight;
  document.getElementById("cards").innerHTML = [
    ["requests", totals.req], ["folds", totals.folds], ["turns re-encoded", totals.turns],
    ["cache hit", totals.prompt ? (totals.cached/totals.prompt*100).toFixed(1)+"%" : "-"],
    ["cached tokens", totals.cached], ["errors", totals.err]
  ].map(([k,v])=>'<div class="card"><div class="k">'+k+'</div><div class="v">'+v+'</div></div>').join("");
  document.getElementById("rows").innerHTML = d.tenants.map(t=>
    '<tr><td>'+t.name+'</td><td>'+t.cap+' / '+t.hard+' / '+t.target+'</td><td>'+t.keep_turns+'</td><td>'+t.requests+'</td><td>'+t.folds+'</td><td>'+t.folded_turns+'</td><td>'+(t.cache_hit_ratio*100).toFixed(1)+'%</td><td>'+t.cached_tokens+'</td><td>'+t.retries+'</td><td>'+t.errors+'</td></tr>'
  ).join("");
  document.getElementById("ts").textContent = new Date().toLocaleTimeString();
}
tick(); setInterval(tick, 3000);
</script>
</body></html>`
