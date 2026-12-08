package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"html/template"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// storeContent writes an upload atomically into ContentDir and records it.
func (s *Server) storeContent(ctx context.Context, name, ctype string, r io.Reader) (contentInfo, error) {
	tmp, err := os.CreateTemp(s.opts.ContentDir, ".upload-*")
	if err != nil {
		return contentInfo{}, err
	}
	defer os.Remove(tmp.Name())
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), r)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return contentInfo{}, err
	}
	if err := os.Rename(tmp.Name(), filepath.Join(s.opts.ContentDir, name)); err != nil {
		return contentInfo{}, err
	}
	if ctype == "" || ctype == "application/octet-stream" {
		ctype = mimeByName(name)
	}
	info := contentInfo{Name: name, Size: n, SHA256: hex.EncodeToString(h.Sum(nil)), ContentType: ctype, URL: "/content/" + name, UploadedAt: s.now()}
	_, err = s.db.ExecContext(ctx, `INSERT INTO content(name,size,sha256,content_type,uploaded_at) VALUES(?,?,?,?,?)
		ON CONFLICT(name) DO UPDATE SET size=excluded.size, sha256=excluded.sha256, content_type=excluded.content_type, uploaded_at=excluded.uploaded_at`,
		info.Name, info.Size, info.SHA256, info.ContentType, info.UploadedAt.Unix())
	return info, err
}

func mimeByName(n string) string {
	switch strings.ToLower(filepath.Ext(n)) {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	case ".svg":
		return "image/svg+xml"
	case ".pdf":
		return "application/pdf"
	case ".mp4":
		return "video/mp4"
	case ".json":
		return "application/json"
	}
	return "application/octet-stream"
}

var uiTmpl = template.Must(template.New("ui").Funcs(template.FuncMap{
	"ago": func(t time.Time) string {
		if t.Unix() <= 0 {
			return "never"
		}
		return time.Since(t).Round(time.Second).String() + " ago"
	},
	"join":   strings.Join,
	"keys":   sortedKeys,
	"string": func(b []byte) string { return string(b) },
}).Parse(`
{{define "head"}}<!doctype html><html><head><meta charset="utf-8"><title>roomnode orchestrator</title>
<style>body{font-family:system-ui,sans-serif;margin:2rem;max-width:72rem}table{border-collapse:collapse;width:100%}
td,th{border-bottom:1px solid #ddd;padding:.35rem .5rem;text-align:left;vertical-align:top;font-size:.9rem}
nav a{margin-right:1rem}code,pre{font-size:.8rem}.err{color:#b00}</style></head><body>
<nav><b>roomnode</b> &nbsp; <a href="/ui/">Devices</a><a href="/ui/groups">Groups</a><a href="/ui/tokens">Enrollment</a>
<a href="/ui/releases">Releases</a><a href="/ui/content">Content</a><a href="/ui/logout">Log out</a></nav><hr>{{end}}
{{define "foot"}}<p><small>JSON API under /api/v1 — see orchestrator/README.md</small></p></body></html>{{end}}

{{define "login"}}<!doctype html><html><head><meta charset="utf-8"><title>roomnode login</title></head>
<body style="font-family:system-ui;margin:4rem"><h1>roomnode orchestrator</h1>{{if .}}<p style="color:#b00">{{.}}</p>{{end}}
<form method="post" action="/ui/login"><input type="password" name="password" placeholder="Admin password" autofocus>
<button>Log in</button></form></body></html>{{end}}

{{define "devices"}}{{template "head"}}<h2>Devices ({{len .}})</h2>
<table><tr><th>ID / host</th><th>Model</th><th>Version</th><th>IPs</th><th>Source</th><th>Add-ons</th><th>Groups</th><th>Config</th><th>Last seen</th></tr>
{{range .}}<tr><td><code>{{.ID}}</code><br>{{.Hostname}}</td><td>{{.Model}} {{.Arch}}</td><td>{{.Version}}</td><td>{{join .IPs ", "}}</td>
<td>{{.CurrentSource}}</td><td>{{$a := .Addons}}{{range keys .Addons}}{{.}}: {{index $a .}}<br>{{end}}</td><td>{{join .Groups ", "}}</td>
<td>{{if eq .AppliedConfigVersion .DesiredConfigVersion}}in sync{{else}}pending ({{.AppliedConfigVersion}} → {{.DesiredConfigVersion}}){{end}}
{{if .ConfigError}}<br><span class="err">{{.ConfigError}}</span>{{end}}</td><td>{{ago .LastSeen}}</td></tr>{{end}}</table>{{template "foot"}}{{end}}

{{define "groups"}}{{template "head"}}<h2>Groups</h2><p>Config layers merge global &lt; groups (by priority) &lt; device.</p>
<h3>Global</h3><pre>{{string .Global}}</pre>
<table><tr><th>Name</th><th>Priority</th><th>Config</th></tr>{{range .Groups}}<tr><td>{{.Name}}</td><td>{{.Priority}}</td><td><pre>{{string .Config}}</pre></td></tr>{{end}}</table>
{{template "foot"}}{{end}}

{{define "tokens"}}{{template "head"}}<h2>Enrollment tokens</h2>
{{if .New}}<p>New token (copy it now, it is not shown again): <code>{{.New}}</code></p>{{end}}
<form method="post" action="/ui/tokens">Label <input name="label"> Groups (comma) <input name="groups"> Expires in <input name="expires_in" placeholder="72h" size="6">
<label><input type="checkbox" name="reusable" value="1"> reusable</label> <button>Create</button></form>
<table><tr><th>ID</th><th>Label</th><th>Reusable</th><th>Groups</th><th>Expires</th><th>Uses</th></tr>
{{range .Tokens}}<tr><td>{{.ID}}</td><td>{{.Label}}</td><td>{{.Reusable}}</td><td>{{join .Groups ", "}}</td><td>{{if .ExpiresAt}}{{.ExpiresAt.Format "2006-01-02 15:04"}}{{else}}never{{end}}</td><td>{{.Uses}}</td></tr>{{end}}</table>
{{template "foot"}}{{end}}

{{define "releases"}}{{template "head"}}<h2>Releases</h2>
<table><tr><th>ID</th><th>Version</th><th>Bundle</th><th>Created</th></tr>{{range .Releases}}<tr><td>{{.ID}}</td><td>{{.Version}}</td><td><code>{{.BundleURL}}</code></td><td>{{.CreatedAt.Format "2006-01-02 15:04"}}</td></tr>{{end}}</table>
<h2>Rollouts</h2><table><tr><th>ID</th><th>Version</th><th>Group</th><th>Stage</th><th>State</th><th>Results</th></tr>
{{range .Rollouts}}<tr><td>{{.ID}}</td><td>{{.Version}}</td><td>{{or .Group "all"}}</td><td>{{index .Stages .Stage}}% ({{.Stage}}/{{len .Stages}})</td><td>{{.State}}</td>
<td>{{range $k, $v := .Counts}}{{$k}}: {{$v}} {{end}}</td></tr>{{end}}</table>{{template "foot"}}{{end}}

{{define "content"}}{{template "head"}}<h2>Content</h2>
<form method="post" action="/api/v1/content" enctype="multipart/form-data"><input type="file" name="file"> <button>Upload</button></form>
<table><tr><th>Name</th><th>Size</th><th>Type</th><th>SHA-256</th></tr>{{range .}}<tr><td><a href="{{.URL}}">{{.Name}}</a></td><td>{{.Size}}</td><td>{{.ContentType}}</td><td><code>{{.SHA256}}</code></td></tr>{{end}}</table>
{{template "foot"}}{{end}}
`))

func (s *Server) uiRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/ui/", http.StatusFound) })
	mux.HandleFunc("GET /ui/login", func(w http.ResponseWriter, r *http.Request) { s.render(w, "login", "") })
	mux.HandleFunc("POST /ui/login", s.uiLogin)
	mux.HandleFunc("GET /ui/logout", func(w http.ResponseWriter, r *http.Request) {
		if c, err := r.Cookie("roomnode_admin"); err == nil {
			s.db.ExecContext(r.Context(), `DELETE FROM admin_tokens WHERE hash=?`, hashSecret(c.Value))
		}
		http.SetCookie(w, &http.Cookie{Name: "roomnode_admin", Path: "/", MaxAge: -1})
		http.Redirect(w, r, "/ui/login", http.StatusSeeOther)
	})
	ui := func(p string, h http.HandlerFunc) {
		mux.HandleFunc(p, func(w http.ResponseWriter, r *http.Request) {
			if !s.isAdmin(r) {
				http.Redirect(w, r, "/ui/login", http.StatusSeeOther)
				return
			}
			h(w, r)
		})
	}
	ui("GET /ui/{$}", func(w http.ResponseWriter, r *http.Request) {
		d, err := s.listDevices(r.Context())
		if err != nil {
			s.internal(w, err)
			return
		}
		s.render(w, "devices", d)
	})
	ui("GET /ui/groups", func(w http.ResponseWriter, r *http.Request) {
		g, err := s.listGroups(r.Context())
		gl, err2 := s.globalConfig(r.Context())
		if err != nil || err2 != nil {
			s.internal(w, err)
			return
		}
		s.render(w, "groups", map[string]any{"Groups": g, "Global": []byte(gl)})
	})
	ui("GET /ui/tokens", func(w http.ResponseWriter, r *http.Request) { s.uiTokens(w, r, "") })
	ui("POST /ui/tokens", func(w http.ResponseWriter, r *http.Request) {
		var groups []string
		for _, g := range strings.Split(r.FormValue("groups"), ",") {
			if g = strings.TrimSpace(g); g != "" {
				groups = append(groups, g)
			}
		}
		info, err := s.CreateEnrollmentToken(r.Context(), tokenReq{
			Label: r.FormValue("label"), Reusable: r.FormValue("reusable") == "1",
			Groups: groups, ExpiresIn: r.FormValue("expires_in"),
		})
		if err != nil {
			httpErr(w, http.StatusBadRequest, err.Error())
			return
		}
		s.uiTokens(w, r, info.Token)
	})
	ui("GET /ui/releases", func(w http.ResponseWriter, r *http.Request) {
		rel, err := s.listReleases(r.Context())
		ro, err2 := s.loadRollouts(r.Context(), "")
		if err != nil || err2 != nil {
			s.internal(w, err)
			return
		}
		s.render(w, "releases", map[string]any{"Releases": rel, "Rollouts": ro})
	})
	ui("GET /ui/content", func(w http.ResponseWriter, r *http.Request) {
		c, err := s.listContent(r.Context())
		if err != nil {
			s.internal(w, err)
			return
		}
		s.render(w, "content", c)
	})
}

func (s *Server) uiTokens(w http.ResponseWriter, r *http.Request, newTok string) {
	t, err := s.listTokensData(r.Context())
	if err != nil {
		s.internal(w, err)
		return
	}
	s.render(w, "tokens", map[string]any{"Tokens": t, "New": newTok})
}

func (s *Server) uiLogin(w http.ResponseWriter, r *http.Request) {
	if !s.checkPassword(r.FormValue("password")) {
		w.WriteHeader(http.StatusUnauthorized)
		s.render(w, "login", "Wrong password")
		return
	}
	tok, exp, err := s.issueAdminToken(r.Context())
	if err != nil {
		s.internal(w, err)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: "roomnode_admin", Value: tok, Path: "/", Expires: exp,
		HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: r.TLS != nil})
	http.Redirect(w, r, "/ui/", http.StatusSeeOther)
}

func (s *Server) render(w http.ResponseWriter, name string, data any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := uiTmpl.ExecuteTemplate(w, name, data); err != nil {
		s.log.Error("render", "tmpl", name, "err", err)
	}
}

