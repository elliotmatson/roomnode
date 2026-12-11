package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"

	"github.com/elliotmatson/roomnode/internal/fleet/fleetapi"
)

// Tags say which rooms; profiles say what they get.
//
// A tag is a label on a room ("North campus", "Classrooms"). Rooms can have
// any number; they are stored in devices.groups_json (the API still calls
// them groups). The groups table lists tag names, so a tag can exist
// before any room has it.
//
// A profile is a named set of fleet settings for the rooms with any of its
// tags, and for rooms chosen one by one. Profiles are kept in order: when
// two set the same thing for a room, the one higher in the list wins.
// A room's config is every-room settings < its profiles < its own settings.

type profile struct {
	ID       string          `json:"id"`
	Name     string          `json:"name"`
	Position int             `json:"position"` // 1 is the top of the list; higher in the list wins
	Config   json.RawMessage `json:"config"`
	Tags     []string        `json:"tags"`
	Rooms    []string        `json:"rooms"` // device IDs
}

const maxProfiles = 200

func (s *Server) listProfiles(ctx context.Context) ([]profile, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,name,position,config_json,tags_json,rooms_json FROM profiles ORDER BY position,id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []profile{}
	for rows.Next() {
		p, err := scanProfile(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func scanProfile(sc interface{ Scan(...any) error }) (profile, error) {
	var p profile
	var c, t, r string
	if err := sc.Scan(&p.ID, &p.Name, &p.Position, &c, &t, &r); err != nil {
		return p, err
	}
	p.Config = json.RawMessage(c)
	json.Unmarshal([]byte(t), &p.Tags)
	json.Unmarshal([]byte(r), &p.Rooms)
	if p.Tags == nil {
		p.Tags = []string{}
	}
	if p.Rooms == nil {
		p.Rooms = []string{}
	}
	return p, nil
}

func (s *Server) loadProfile(ctx context.Context, id string) (profile, error) {
	return scanProfile(s.db.QueryRowContext(ctx, `SELECT id,name,position,config_json,tags_json,rooms_json FROM profiles WHERE id=?`, id))
}

// saveProfile creates or updates a profile. A new one goes to the bottom
// of the list (it wins over nothing) unless it has a position.
func (s *Server) saveProfile(ctx context.Context, p profile) (profile, error) {
	p.Name = strings.TrimSpace(p.Name)
	if p.Name == "" || len(p.Name) > 100 {
		return p, errors.New("enter a name (100 characters at most)")
	}
	if len(p.Config) == 0 {
		p.Config = json.RawMessage("{}")
	}
	if !validObject(p.Config) {
		return p, errors.New("config must be a JSON object")
	}
	var err error
	if p.Tags, err = cleanTags(p.Tags); err != nil {
		return p, err
	}
	p.Rooms = cleanList(p.Rooms)
	if p.ID == "" {
		p.ID = newPresentationID()
	}
	var exists bool
	var pos int
	if s.db.QueryRowContext(ctx, `SELECT position FROM profiles WHERE id=?`, p.ID).Scan(&pos) == nil {
		exists = true
	}
	if !exists {
		var n int
		s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM profiles`).Scan(&n)
		if n >= maxProfiles {
			return p, fmt.Errorf("there can be %d profiles at most", maxProfiles)
		}
	}
	if p.Position <= 0 {
		if exists {
			p.Position = pos
		} else {
			s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(position),0)+1 FROM profiles`).Scan(&p.Position)
		}
	}
	t, _ := json.Marshal(p.Tags)
	r, _ := json.Marshal(p.Rooms)
	if _, err := s.db.ExecContext(ctx, `INSERT INTO profiles(id,name,position,config_json,tags_json,rooms_json) VALUES(?,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET name=excluded.name, position=excluded.position, config_json=excluded.config_json,
		tags_json=excluded.tags_json, rooms_json=excluded.rooms_json`,
		p.ID, p.Name, p.Position, string(p.Config), string(t), string(r)); err != nil {
		return p, err
	}
	for _, tag := range p.Tags {
		s.ensureTag(ctx, tag)
	}
	return p, s.placeProfile(ctx, p.ID, p.Position)
}

// placeProfile puts profile id at position pos (1 is the top) and
// numbers the list 1..n.
func (s *Server) placeProfile(ctx context.Context, id string, pos int) error {
	ps, err := s.listProfiles(ctx)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(ps, func(p profile) bool { return p.ID == id })
	if i < 0 {
		return nil
	}
	me := ps[i]
	ps = slices.Delete(ps, i, i+1)
	pos = min(max(pos, 1), len(ps)+1)
	ps = slices.Insert(ps, pos-1, me)
	for k, p := range ps {
		if p.Position != k+1 || p.ID == id {
			if _, err := s.db.ExecContext(ctx, `UPDATE profiles SET position=? WHERE id=?`, k+1, p.ID); err != nil {
				return err
			}
		}
	}
	return nil
}

// renumberProfiles makes positions 1..n in list order.
func (s *Server) renumberProfiles(ctx context.Context) error {
	ps, err := s.listProfiles(ctx)
	if err != nil {
		return err
	}
	for i, p := range ps {
		if p.Position != i+1 {
			if _, err := s.db.ExecContext(ctx, `UPDATE profiles SET position=? WHERE id=?`, i+1, p.ID); err != nil {
				return err
			}
		}
	}
	return nil
}

// moveProfile moves a profile one place up (-1) or down (+1).
func (s *Server) moveProfile(ctx context.Context, id string, by int) error {
	ps, err := s.listProfiles(ctx)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(ps, func(p profile) bool { return p.ID == id })
	j := i + by
	if i < 0 || j < 0 || j >= len(ps) {
		return nil
	}
	ps[i], ps[j] = ps[j], ps[i]
	for k, p := range ps {
		if _, err := s.db.ExecContext(ctx, `UPDATE profiles SET position=? WHERE id=?`, k+1, p.ID); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) deleteProfile(ctx context.Context, id string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM profiles WHERE id=?`, id); err != nil {
		return err
	}
	return s.renumberProfiles(ctx)
}

// applies reports whether profile p is for room d.
func (p profile) applies(d fleetapi.Device) bool {
	if slices.Contains(p.Rooms, d.ID) {
		return true
	}
	for _, t := range p.Tags {
		if slices.Contains(d.Groups, t) {
			return true
		}
	}
	return false
}

// profilesFor returns the profiles for room d, in list order.
func profilesFor(all []profile, d fleetapi.Device) []profile {
	var out []profile
	for _, p := range all {
		if p.applies(d) {
			out = append(out, p)
		}
	}
	return out
}

// ---- tags ----

func validTagName(n string) bool { return validGroupName(n) }

func cleanList(in []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, v := range in {
		v = strings.TrimSpace(v)
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	sort.Strings(out)
	return out
}

func cleanTags(in []string) ([]string, error) {
	out := cleanList(in)
	for _, t := range out {
		if !validTagName(t) {
			return nil, fmt.Errorf("tag %q: use letters, numbers, spaces, - _ or . (64 at most)", t)
		}
	}
	return out, nil
}

func (s *Server) ensureTag(ctx context.Context, name string) {
	s.db.ExecContext(ctx, `INSERT INTO groups(name,priority,config_json) VALUES(?,0,'{}') ON CONFLICT(name) DO NOTHING`, name)
}

type tagInfo struct {
	Name     string   `json:"name"`
	Rooms    int      `json:"rooms"`
	Profiles []string `json:"profiles"`
}

// listTags returns every tag: those listed, on rooms, or used by profiles.
func (s *Server) listTags(ctx context.Context) ([]tagInfo, error) {
	by := map[string]*tagInfo{}
	get := func(n string) *tagInfo {
		if by[n] == nil {
			by[n] = &tagInfo{Name: n, Profiles: []string{}}
		}
		return by[n]
	}
	rows, err := s.db.QueryContext(ctx, `SELECT name FROM groups`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var n string
		if rows.Scan(&n) == nil {
			get(n)
		}
	}
	rows.Close()
	devs, err := s.listDevices(ctx)
	if err != nil {
		return nil, err
	}
	for _, d := range devs {
		for _, g := range d.Groups {
			get(g).Rooms++
		}
	}
	ps, err := s.listProfiles(ctx)
	if err != nil {
		return nil, err
	}
	for _, p := range ps {
		for _, t := range p.Tags {
			get(t).Profiles = append(get(t).Profiles, p.Name)
		}
	}
	out := make([]tagInfo, 0, len(by))
	for _, t := range by {
		out = append(out, *t)
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name) })
	return out, nil
}

func (s *Server) tagNames(ctx context.Context) []string {
	ts, _ := s.listTags(ctx)
	out := make([]string, len(ts))
	for i, t := range ts {
		out[i] = t.Name
	}
	return out
}

// deleteTag removes a tag from the list, rooms, profiles and joining codes.
func (s *Server) deleteTag(ctx context.Context, name string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM groups WHERE name=?`, name); err != nil {
		return err
	}
	strip := func(table, key, col string) error {
		rows, err := tx.QueryContext(ctx, fmt.Sprintf(`SELECT %s,%s FROM %s`, key, col, table))
		if err != nil {
			return err
		}
		type upd struct {
			key any
			val string
		}
		var ups []upd
		for rows.Next() {
			var k any
			var raw string
			if err := rows.Scan(&k, &raw); err != nil {
				rows.Close()
				return err
			}
			var list []string
			json.Unmarshal([]byte(raw), &list)
			if i := slices.Index(list, name); i >= 0 {
				list = slices.Delete(list, i, i+1)
				if list == nil {
					list = []string{}
				}
				b, _ := json.Marshal(list)
				ups = append(ups, upd{k, string(b)})
			}
		}
		rows.Close()
		for _, u := range ups {
			if _, err := tx.ExecContext(ctx, fmt.Sprintf(`UPDATE %s SET %s=? WHERE %s=?`, table, col, key), u.val, u.key); err != nil {
				return err
			}
		}
		return nil
	}
	for _, t := range [][3]string{{"devices", "id", "groups_json"}, {"profiles", "id", "tags_json"}, {"enrollment_tokens", "id", "groups_json"}, {"presentations", "id", "tags_json"}} {
		if err := strip(t[0], t[1], t[2]); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ---- API ----

func (s *Server) listProfilesH(w http.ResponseWriter, r *http.Request) {
	ps, err := s.listProfiles(r.Context())
	if err != nil {
		s.internal(w, err)
		return
	}
	writeJSON(w, http.StatusOK, ps)
}

func (s *Server) putProfile(w http.ResponseWriter, r *http.Request) {
	var p profile
	if err := readJSON(r, &p); err != nil {
		badBody(w, err)
		return
	}
	p.ID = r.PathValue("id")
	if !validProfileID(p.ID) {
		httpErr(w, http.StatusBadRequest, "profile id: use 1-32 letters, numbers, - or _")
		return
	}
	p, err := s.saveProfile(r.Context(), p)
	if err != nil {
		httpErr(w, http.StatusBadRequest, err.Error())
		return
	}
	p, _ = s.loadProfile(r.Context(), p.ID)
	writeJSON(w, http.StatusOK, p)
}

func validProfileID(id string) bool {
	if id == "" || len(id) > 32 {
		return false
	}
	for _, r := range id {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

func (s *Server) deleteProfileH(w http.ResponseWriter, r *http.Request) {
	if err := s.deleteProfile(r.Context(), r.PathValue("id")); err != nil {
		s.internal(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) listTagsH(w http.ResponseWriter, r *http.Request) {
	ts, err := s.listTags(r.Context())
	if err != nil {
		s.internal(w, err)
		return
	}
	writeJSON(w, http.StatusOK, ts)
}

// groupsGone answers the old groups API.
func (s *Server) groupsGone(w http.ResponseWriter, r *http.Request) {
	httpErr(w, http.StatusGone, "groups were replaced by tags (/api/v1/tags, and a device's \"groups\") and profiles (/api/v1/profiles)")
}

// ---- pages ----

type profileRow struct {
	profile
	Keys     []string
	RoomsN   int // rooms it applies to
	Targets  string
	First    bool
	Last     bool
	TagLinks []string
}

func (s *Server) uiProfiles(w http.ResponseWriter, r *http.Request, ss session) {
	ps, err := s.listProfiles(r.Context())
	if err != nil {
		s.internal(w, err)
		return
	}
	devs, _ := s.listDevices(r.Context())
	names := map[string]string{}
	for _, d := range devs {
		names[d.ID] = deviceName(d)
	}
	rows := make([]profileRow, len(ps))
	for i, p := range ps {
		var m map[string]any
		json.Unmarshal(p.Config, &m)
		row := profileRow{profile: p, Keys: sortedKeysAny(m), First: i == 0, Last: i == len(ps)-1}
		for _, d := range devs {
			if p.applies(d) {
				row.RoomsN++
			}
		}
		row.Targets = targetText(p, names)
		rows[i] = row
	}
	p := s.page(r, ss, "Profiles", "profiles")
	p.D = rows
	s.render(w, http.StatusOK, "profiles", p)
}

// targetText says which rooms a profile is for: "Tags: A, B; rooms: X".
func targetText(p profile, names map[string]string) string {
	var parts []string
	if len(p.Tags) > 0 {
		parts = append(parts, "Tags: "+strings.Join(p.Tags, ", "))
	}
	if len(p.Rooms) > 0 {
		var rs []string
		for _, id := range p.Rooms {
			n := names[id]
			if n == "" {
				n = "removed room"
			}
			rs = append(rs, n)
		}
		sort.Strings(rs)
		parts = append(parts, "Rooms: "+strings.Join(rs, ", "))
	}
	return strings.Join(parts, "; ")
}

func (s *Server) uiProfileCreate(w http.ResponseWriter, r *http.Request, ss session) {
	p, err := s.saveProfile(r.Context(), profile{Name: r.FormValue("name")})
	if err != nil {
		back(w, r, "/ui/profiles", "", capitalize(err.Error())+".")
		return
	}
	s.log.Info("profile created", "id", p.ID, "by", ss.User)
	back(w, r, "/ui/profiles/"+p.ID, "Profile created. Choose the rooms it's for and the settings it applies.", "")
}

func capitalize(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// uiProfileEdit handles a profile's own forms, by "do": rename, targets,
// up, down, delete.
func (s *Server) uiProfileEdit(w http.ResponseWriter, r *http.Request, ss session) {
	ctx := r.Context()
	p, err := s.loadProfile(ctx, r.PathValue("pid"))
	if errors.Is(err, sql.ErrNoRows) {
		s.uiFail(w, r, http.StatusNotFound, "No such profile.")
		return
	} else if err != nil {
		s.internal(w, err)
		return
	}
	here := "/ui/profiles/" + p.ID
	switch r.FormValue("do") {
	case "rename":
		p.Name = r.FormValue("name")
	case "targets":
		p.Tags = append(r.Form["tag"], splitTags(r.FormValue("new_tags"))...)
		p.Rooms = r.Form["room"]
	case "up", "down":
		by := -1
		if r.FormValue("do") == "down" {
			by = 1
		}
		if err := s.moveProfile(ctx, p.ID, by); err != nil {
			s.internal(w, err)
			return
		}
		back(w, r, "/ui/profiles", "", "")
		return
	case "delete":
		if err := s.deleteProfile(ctx, p.ID); err != nil {
			s.internal(w, err)
			return
		}
		s.log.Info("profile deleted", "id", p.ID, "by", ss.User)
		back(w, r, "/ui/profiles", "Deleted "+p.Name+".", "")
		return
	default:
		back(w, r, here, "", "Unknown action.")
		return
	}
	if _, err := s.saveProfile(ctx, p); err != nil {
		back(w, r, here, "", "Nothing was saved. "+capitalize(err.Error())+".")
		return
	}
	s.log.Info("profile changed", "id", p.ID, "do", r.FormValue("do"), "by", ss.User)
	back(w, r, here, "Saved. Rooms pick up the change within a minute.", "")
}

// profileTargets is the "Applies to" part of a profile's page.
type profileTargets struct {
	Tags  []checkBox
	Rooms []checkBox
}

type checkBox struct {
	Value, Label string
	On           bool
}

func (s *Server) profileTargets(ctx context.Context, p profile) profileTargets {
	var t profileTargets
	for _, n := range s.tagNames(ctx) {
		t.Tags = append(t.Tags, checkBox{n, n, slices.Contains(p.Tags, n)})
	}
	devs, _ := s.listDevices(ctx)
	for _, d := range devs {
		t.Rooms = append(t.Rooms, checkBox{d.ID, deviceName(d), slices.Contains(p.Rooms, d.ID)})
	}
	sort.Slice(t.Rooms, func(i, j int) bool { return strings.ToLower(t.Rooms[i].Label) < strings.ToLower(t.Rooms[j].Label) })
	return t
}

func (s *Server) uiTags(w http.ResponseWriter, r *http.Request, ss session) {
	ts, err := s.listTags(r.Context())
	if err != nil {
		s.internal(w, err)
		return
	}
	p := s.page(r, ss, "Tags", "tags")
	p.D = ts
	s.render(w, http.StatusOK, "tags", p)
}

func (s *Server) uiTagCreate(w http.ResponseWriter, r *http.Request, ss session) {
	name := strings.TrimSpace(r.FormValue("name"))
	if !validTagName(name) {
		back(w, r, "/ui/tags", "", "Use letters, numbers, spaces, - _ or . in a tag (64 at most).")
		return
	}
	s.ensureTag(r.Context(), name)
	back(w, r, "/ui/tags", "Added the tag "+name+". Put it on rooms from each room's page, or choose it in a profile.", "")
}

func (s *Server) uiTagDelete(w http.ResponseWriter, r *http.Request, ss session) {
	name := r.PathValue("name")
	if err := s.deleteTag(r.Context(), name); err != nil {
		s.internal(w, err)
		return
	}
	s.log.Info("tag deleted", "tag", name, "by", ss.User)
	back(w, r, "/ui/tags", "Deleted the tag "+name+".", "")
}

// tagDeleteQuestion is the confirmation for deleting a tag.
func tagDeleteQuestion(t tagInfo) string {
	q := "Delete the tag " + t.Name + "?"
	switch t.Rooms {
	case 0:
	case 1:
		q += " It comes off 1 room."
	default:
		q += fmt.Sprintf(" It comes off %d rooms.", t.Rooms)
	}
	if len(t.Profiles) > 0 {
		q += " Profiles using it (" + strings.Join(t.Profiles, ", ") + ") stop applying to those rooms."
	}
	return q
}

// oldGroupPage sends the old group pages to their replacements.
func (s *Server) oldGroupPage(w http.ResponseWriter, r *http.Request, _ session) {
	to := "/ui/tags"
	if r.PathValue("name") != "" {
		to = "/ui/profiles"
	}
	http.Redirect(w, r, to, http.StatusMovedPermanently)
}

func tagsPath(name string) string { return "/ui/tags/" + url.PathEscape(name) }

// splitTags splits a typed list of tags on commas; tags can have spaces.
func splitTags(s string) []string {
	var out []string
	for _, t := range strings.Split(s, ",") {
		if t = strings.TrimSpace(t); t != "" {
			out = append(out, t)
		}
	}
	return out
}
