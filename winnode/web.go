package winnode

import (
	"bufio"
	"context"
	"crypto/subtle"
	"encoding/json"
	"html/template"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"time"
)

// Handler serves the local status page on StatusAddr:
//
//	/                 status page (pairing code in large pixel type, links)
//	/api/status       State as JSON (the tray app)
//	/logs             service log and the node's journal
//	/setup...         the node's Setup Mode page in the distro (self-hosted, no Panel yet)
//	/api/control/...  uninstall, for the uninstaller (needs the control token)
type Handler struct {
	Svc *Service
	// Token returns the control token (read from a file only admins can read).
	Token func() (string, error)
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Only answer for our own address, so web pages cannot reach this through DNS
	// rebinding; state-changing requests must not come from another origin.
	if !localHost(r.Host) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		if o := r.Header.Get("Origin"); o != "" {
			if u, err := url.Parse(o); err != nil || !localHost(u.Host) {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
		}
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	switch {
	case r.URL.Path == "/":
		h.page(w)
	case r.URL.Path == "/api/status":
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(h.Svc.State())
	case r.URL.Path == "/logs":
		h.logs(w, r)
	case r.URL.Path == "/api/control/uninstall":
		h.uninstall(w, r)
	case r.URL.Path == "/setup" || strings.HasPrefix(r.URL.Path, "/setup/"):
		h.setup(w, r)
	default:
		http.NotFound(w, r)
	}
}

func localHost(host string) bool {
	_, port, _ := net.SplitHostPort(StatusAddr)
	return host == "127.0.0.1:"+port || host == "localhost:"+port
}

func (h *Handler) uninstall(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	want, err := h.Token()
	got := r.Header.Get("X-Control-Token")
	if err != nil || want == "" || subtle.ConstantTimeCompare([]byte(want), []byte(got)) != 1 {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Minute)
	defer cancel()
	if err := h.Svc.Uninstall(ctx, r.URL.Query().Get("purge") == "1"); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) logs(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = io.WriteString(w, "== VAManager 2.0 Node service ("+h.Svc.Paths.ServiceLog()+")\n\n")
	_, _ = io.WriteString(w, tailFile(h.Svc.Paths.ServiceLog(), 200))
	_, _ = io.WriteString(w, "\n== Node (journalctl -u vamanager2-node, in the VAManager2 WSL distro)\n\n")
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	out, err := h.Svc.WSL.NodeLogs(ctx, 300)
	if err != nil {
		_, _ = io.WriteString(w, "(not available: "+err.Error()+")\n")
		return
	}
	_, _ = w.Write(out)
}

// tailFile returns the last n lines of a file.
func tailFile(path string, n int) string {
	f, err := os.Open(path)
	if err != nil {
		return "(no log yet)\n"
	}
	defer f.Close()
	var lines []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		lines = append(lines, sc.Text())
		if len(lines) > n {
			lines = lines[1:]
		}
	}
	return strings.Join(lines, "\n") + "\n"
}

func (h *Handler) setup(w http.ResponseWriter, r *http.Request) {
	st := h.Svc.State()
	if st.Node == nil || st.Node.Phase != "setup" {
		http.Redirect(w, r, "/", http.StatusFound)
		return
	}
	host := "127.0.0.1"
	if st.Network != NetMirrored {
		ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		addr, err := h.Svc.WSL.Address(ctx)
		cancel()
		if err != nil {
			http.Error(w, "The node is not reachable yet: "+err.Error(), http.StatusBadGateway)
			return
		}
		host = addr
	}
	target := &url.URL{Scheme: "http", Host: net.JoinHostPort(host, SetupPort)}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.Out.Host = "localhost:" + SetupPort
			pr.Out.Header.Del("Origin")
		},
	}
	proxy.ServeHTTP(w, r)
}

// --- page --------------------------------------------------------------------------------

type pageData struct {
	State      State
	Status     string
	StatusTone string
	Code       template.HTML
	CodeText   string
	CodeLabel  string
	Expires    string
	PanelLink  string
	SetupLink  bool
	Relay      string
}

func (h *Handler) page(w http.ResponseWriter) {
	st := h.Svc.State()
	d := pageData{State: st, Status: "Starting", StatusTone: "warn"}
	switch {
	case st.Phase == PhaseError:
		d.Status, d.StatusTone = "Problem", "bad"
	case st.Phase == PhaseImporting || st.Phase == PhaseBooting || st.Phase == PhaseStarting:
		d.Status = "Setting up"
	case st.Phase == PhaseStopping:
		d.Status, d.StatusTone = "Stopping", "bad"
	case st.Online():
		d.Status, d.StatusTone = "Online", "ok"
	case st.Node != nil && st.Node.Phase == "pairing":
		d.Status = "Waiting to be paired"
	case st.Node != nil && st.Node.Phase == "setup":
		d.Status = "Needs a Panel address"
	default:
		d.Status, d.StatusTone = "Offline", "bad"
	}
	if n := st.Node; n != nil {
		if n.PanelURL != "" {
			d.PanelLink = strings.TrimRight(n.PanelURL, "/") + "/nodes"
		}
		switch {
		case n.Phase == "pairing" && n.PairingCode != "":
			d.CodeText, d.CodeLabel = n.PairingCode, "Pairing code"
			if !n.CodeExpiresAt.IsZero() {
				d.Expires = n.CodeExpiresAt.Local().Format("15:04")
			}
		case n.Phase == "setup" && n.SetupCode != "":
			d.CodeText, d.CodeLabel, d.SetupLink = n.SetupCode, "Setup code", true
		}
		if n.Relay != nil {
			d.Relay = n.Relay.Provider + " (" + n.Relay.State + ")"
			if n.Relay.Error != "" {
				d.Relay += ": " + n.Relay.Error
			}
		}
	}
	if d.CodeText != "" {
		d.Code = template.HTML(PixelSVG(d.CodeText, 10, "#8cc85f")) // #nosec G203 -- generated SVG, text is escaped
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; img-src data:")
	_ = pageTmpl.Execute(w, d)
}

var pageTmpl = template.Must(template.New("page").Parse(`<!DOCTYPE html>
<html lang="en"><head><meta charset="utf-8"><title>VAManager 2.0 Node</title>
<meta http-equiv="refresh" content="5">
<style>
body{margin:0;background:#1b1d21;color:#e8e6e1;font:15px/1.5 system-ui,"Segoe UI",sans-serif}
main{max-width:640px;margin:40px auto;padding:0 16px}
.card{background:#24272c;border:2px solid #121316;box-shadow:inset 2px 2px 0 rgb(255 255 255/.10),inset -2px -2px 0 rgb(0 0 0/.45);padding:20px;margin-bottom:16px}
h1{font-size:20px;margin:0 0 12px}
.pill{display:inline-block;padding:2px 10px;border:2px solid #121316;font-weight:600}
.ok{background:#6fb546;color:#121316}.warn{background:#e0a526;color:#121316}.bad{background:#d9533f;color:#121316}
.code{margin:16px 0;overflow-x:auto}
.btn{display:inline-block;background:#6fb546;color:#121316;border:2px solid #121316;padding:6px 14px;font-weight:600;text-decoration:none;cursor:pointer;font-size:15px;margin:4px 8px 4px 0}
.btn.alt{background:#373a41;color:#e8e6e1}
dl{display:grid;grid-template-columns:max-content 1fr;gap:4px 16px;margin:0}dt{color:#9a9890}dd{margin:0}
.muted{color:#9a9890}.warnings{color:#e0a526}
a{color:#8cc85f}
</style></head><body><main>
<div class="card">
<h1>VAManager 2.0 Node <span class="pill {{.StatusTone}}">{{.Status}}</span></h1>
{{with .State.Message}}<p>{{.}}</p>{{end}}
{{if .CodeText}}
<div class="muted">{{.CodeLabel}}</div>
<div class="code">{{.Code}}</div>
<button class="btn" id="copy" data-code="{{.CodeText}}">Copy</button>
{{if .SetupLink}}<a class="btn" href="/setup">Open Setup</a>
<p class="muted">Open Setup and enter this code to choose the Panel this node pairs with.</p>
{{else}}{{if .PanelLink}}<a class="btn" href="{{.PanelLink}}" target="_blank" rel="noopener">Open Panel</a>{{end}}
<p class="muted">Enter the code in your Panel under Nodes &gt; Add node.{{with .Expires}} It changes at {{.}}.{{end}}</p>{{end}}
{{else if .PanelLink}}<a class="btn" href="{{.PanelLink}}" target="_blank" rel="noopener">Open Panel</a>{{end}}
</div>
<div class="card"><dl>
<dt>Edition</dt><dd>{{.State.Edition}}</dd>
{{with .State.Node}}{{with .PanelURL}}<dt>Panel</dt><dd>{{.}}</dd>{{end}}{{end}}
{{with .Relay}}<dt>Relay</dt><dd>{{.}}</dd>{{end}}
<dt>Networking</dt><dd>{{.State.Network}}</dd>
{{if .State.Ports}}<dt>Open ports</dt><dd>{{range $i, $p := .State.Ports}}{{if $i}}, {{end}}{{$p}}{{end}}</dd>{{end}}
</dl>
{{range .State.Warnings}}<p class="warnings">{{.}}</p>{{end}}
<p><a class="btn alt" href="/logs" target="_blank">View logs</a></p>
</div>
</main>
<script>
var b=document.getElementById("copy");
if(b){b.onclick=function(){var c=b.dataset.code;
 function done(){b.textContent="Copied";setTimeout(function(){b.textContent="Copy"},1500)}
 if(navigator.clipboard){navigator.clipboard.writeText(c).then(done)}else{var t=document.createElement("textarea");t.value=c;document.body.appendChild(t);t.select();document.execCommand("copy");t.remove();done()}}}
</script>
</body></html>`))
