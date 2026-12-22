package importer

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// onBoth runs a test against the server of today and the one that refuses
// what it holds.
func onBoth(t *testing.T, test func(t *testing.T, f *storeFake)) {
	t.Run("old server", func(t *testing.T) { test(t, newStore(t)) })
	t.Run("new server", func(t *testing.T) { test(t, newChoiceStore(t)) })
}

func newChoiceStore(t *testing.T) *storeFake {
	f := newStore(t)
	f.choices = true
	return f
}

// numbersAsText is a sent plan with each number as its digits in quotes, so
// an entry reads as a map of strings.
func numbersAsText(b []byte) []byte {
	var p struct {
		Files []map[string]any `json:"files"`
	}
	json.Unmarshal(b, &p)
	for _, f := range p.Files {
		for k, v := range f {
			f[k] = fmt.Sprint(v)
		}
	}
	out, _ := json.Marshal(p)
	return out
}

// write gives d a new revision.
func (d *fakeDoc) write(body string) {
	d.Old = append(d.Old, d.Body)
	d.Body = body
	d.Revisions++
}

// edit is a person changing the document in Smrit.
func (f *storeFake) edit(id, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	d := f.byID(id)
	d.write(body)
	d.Edited = true
}

func (f *storeFake) doc(slug string) fakeDoc {
	f.mu.Lock()
	defer f.mu.Unlock()
	if d := f.docs[slug]; d != nil {
		return *d
	}
	return fakeDoc{}
}

func trimmed(s string) string { return strings.Trim(s, " \t\r\n") }

func onlyHeadings(s string) bool {
	for _, l := range strings.Split(s, "\n") {
		if trimmed(l) != "" && !strings.HasPrefix(l, "#") {
			return false
		}
	}
	return true
}

// held is the newest revision of d with body's text, or 0.
func (d *fakeDoc) held(body string) int {
	if trimmed(d.Body) == trimmed(body) {
		return d.Revisions
	}
	for i := len(d.Old) - 1; i >= 0; i-- {
		if trimmed(d.Old[i]) == trimmed(body) {
			return i + 1
		}
	}
	return 0
}

// holder finds the document that holds a file: one imported under its name
// in the space, the one saying the same today first and then the oldest;
// else, unless it is only headings, any with its text.
func (f *storeFake) holder(space, slug, body string) (d *fakeDoc, by string) {
	var all []*fakeDoc
	for _, d := range f.docs {
		all = append(all, d)
	}
	slices.SortFunc(all, func(a, b *fakeDoc) int { return strings.Compare(a.ID, b.ID) })
	for _, x := range all {
		if x.Imported && x.Base == slug && x.Space == space && (d == nil || (d.held(body) != d.Revisions && x.held(body) == x.Revisions)) {
			d = x
		}
	}
	if d != nil {
		return d, "name"
	}
	if onlyHeadings(body) {
		return nil, ""
	}
	for _, x := range all {
		if h := x.held(body); h > 0 && (d == nil || (d.held(body) != d.Revisions && h == x.Revisions)) {
			d = x
		}
	}
	return d, "text"
}

// answer is the import route that refuses what Smrit holds.
func (f *storeFake) answer(w http.ResponseWriter, rec received, commit bool) {
	space, _, _ := strings.Cut(rec.Space, "/")
	bad := 0
	for _, pe := range rec.Plan.Files {
		_, id := pe["document_id"]
		_, base := pe["base_revision"]
		switch pe["on_match"] {
		case "overwrite":
			if !id || !base {
				bad++
			}
		case "new", "":
			if id || base {
				bad++
			}
		default:
			bad++
		}
	}
	if bad > 0 {
		w.WriteHeader(http.StatusUnprocessableEntity)
		fmt.Fprintf(w, `{"error":"validation","detail":"the plan does not parse: %d invalid entries"}`, bad)
		return
	}
	var items []map[string]any
	texts, over := map[string]string{}, map[string]string{}
	for _, pe := range rec.Plan.Files {
		path, slug, body := pe["relative_path"], pe["slug"], rec.Files[pe["relative_path"]]
		name := path[strings.LastIndex(path, "/")+1:]
		got := sum(body)
		if f.tamper[path] {
			got = sum(body + "x")
		}
		it := map[string]any{"relative_path": path, "received_sha256": got, "match": nil, "document_id": nil}
		if commit {
			it["revision"], it["error"] = nil, nil
		} else {
			it["reason"], it["similar"] = nil, []any{}
		}
		items = append(items, it)
		refuse := func(msg string, d *fakeDoc, by string) {
			if commit {
				it["status"], it["error"] = "failed", msg
			} else {
				it["action"], it["reason"] = "rejected", msg
			}
			if d == nil {
				return
			}
			m := map[string]any{"document_id": d.ID, "title": d.Title, "revision": d.Revisions, "by": by,
				"matched_revision": nil, "edited_since_import": d.Edited, "archived": false}
			if h := d.held(body); h > 0 {
				m["matched_revision"] = h
			}
			it["match"] = m
		}
		if msg, ok := f.failOnce[path]; ok && commit {
			delete(f.failOnce, path)
			refuse(msg, nil, "")
			continue
		}
		var target *fakeDoc
		switch pe["on_match"] {
		case "":
			if d, by := f.holder(space, slug, body); d != nil {
				refuse(fmt.Sprintf("Smrit already holds this as %q (smrit.ai/d/%s).", d.Title, d.ID), d, by)
				continue
			}
			if first := texts[trimmed(body)]; first != "" {
				refuse("This file has the same text as "+first+", which comes first in this import.", nil, "")
				continue
			}
		case "overwrite":
			target = f.byID(pe["document_id"])
			if first := over[pe["document_id"]]; first != "" {
				refuse("This file would overwrite the document that "+first+" overwrites, which comes first in this import.", nil, "")
				continue
			}
			if target == nil || target.Space != space {
				refuse(name+" could not be imported", nil, "")
				continue
			}
			if pe["base_revision"] != strconv.Itoa(target.Revisions) {
				refuse(name+" would overwrite a document that has changed since the revision you named; read it again before you choose", nil, "")
				continue
			}
		}
		status, action := "created", "create"
		switch {
		case target != nil && trimmed(target.Body) == trimmed(body):
			status, action = "unchanged", "unchanged"
		case target != nil:
			status, action = "updated", "update"
		}
		if status != "unchanged" {
			if !onlyHeadings(body) && texts[trimmed(body)] == "" {
				texts[trimmed(body)] = path
			}
			if target != nil {
				over[target.ID] = path
			}
		}
		if !commit {
			it["action"], it["slug"] = action, slug
			if target != nil {
				it["document_id"] = target.ID
			}
			continue
		}
		if target == nil {
			key := slug
			for n := 2; f.docs[key] != nil; n++ {
				key = fmt.Sprintf("%s-%d", slug, n)
			}
			target = f.add(key, pe["title"], body)
			target.Base, target.Space, target.Imported = slug, space, true
		} else if status == "updated" {
			target.write(body)
		}
		it["status"], it["document_id"], it["revision"] = status, target.ID, target.Revisions
	}
	f.reply(w, rec, commit, items)
}
