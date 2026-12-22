package importer

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"

	"github.com/smrit-ai/cli/internal/mcp"
	"github.com/smrit-ai/cli/internal/plan"
	"github.com/smrit-ai/cli/internal/scan"
	"github.com/smrit-ai/cli/internal/state"
)

// past are the runs on this machine that imported the same folder into the
// same organization, oldest first.
type past []*state.Run

// pastRuns reads them, all but the run named not. It writes nothing.
func pastRuns(dir, org, root, not string) past {
	if dir == "" || org == "" {
		return nil
	}
	var out past
	ids, _ := state.RunIDs(dir)
	for _, id := range ids {
		if id == not {
			continue
		}
		run, err := state.LoadRun(dir, id)
		if err == nil && run.Org.ID == org && filepath.Clean(run.Root) == filepath.Clean(root) {
			out = append(out, run)
		}
	}
	return out
}

// made is the state a finished run holds of e, a workbook or an object, when
// its plan entry is still what e asks for. The newest such run wins.
func (p past) made(e plan.Entry, same func(planned plan.PlanEntry, s state.EntryState) bool) string {
	for i := len(p) - 1; i >= 0; i-- {
		s := p[i].Entries[e.Path]
		if p[i].Phase != state.PhaseFinished || s.Kind != e.Kind || !state.Done(s.Status) || s.ID == "" {
			continue
		}
		for _, planned := range p[i].Plan.Entries {
			if planned.Path != e.Path || planned.Kind != e.Kind {
				continue
			}
			if same(planned, s) {
				return s.ID
			}
			break
		}
	}
	return ""
}

// object is the id of the object a finished run stored from e's exact bytes
// at e's path, with the same scope and the same type, or "". An object of
// another scope or type is not what the plan asks for now, so a new one is
// made.
func (p past) object(e plan.Entry, ctype string) string {
	return p.made(e, func(planned plan.PlanEntry, s state.EntryState) bool {
		mt, ok := objectType(plan.Entry{PlanEntry: planned})
		return ok && mt == ctype && planned.Scope == e.Scope && s.SourceSHA256 != "" && s.SourceSHA256 == e.SHA256
	})
}

// link gives the plan's objects and workbooks the ids a finished run gave
// them, where nothing else has. A document that run imported holds its links
// with those ids, and is recognised only when they are written the same.
func (p past) link(es []plan.Entry, ix *linkIndex) {
	for _, e := range es {
		if ix.ids[e.Path] != "" {
			continue
		}
		id := ""
		switch e.Kind {
		case scan.KindObject:
			if ctype, ok := objectType(e); ok {
				id = p.object(e, ctype)
			}
		case scan.KindWorkbook:
			id = p.made(e, func(planned plan.PlanEntry, _ state.EntryState) bool {
				return planned.Title == e.PlanEntry.Title && planned.Space == e.PlanEntry.Space
			})
		}
		if id != "" {
			ix.ids[e.Path] = id
		}
	}
}

// resumable is the newest run of this same plan that wrote one of the
// documents left, by path, or may have before its answer was lost. Resumed,
// it completes their links.
func (p past) resumable(planSHA256 string, left map[string]string) string {
	for i := len(p) - 1; i >= 0; i-- {
		if planSHA256 == "" || p[i].PlanSHA256 != planSHA256 {
			continue
		}
		for path, id := range left {
			s := p[i].Entries[path]
			if (state.Done(s.Status) && s.ID == id) || (s.Status == statusPending && s.SentSHA256 != "") {
				return p[i].ID
			}
		}
	}
	return ""
}

// placed is a reported file, the space it goes into, and what is said of it.
type placed struct {
	path, space string
	held        *Held
}

// maxLookUps is how many documents one report asks the space of. Each is a
// paced request with nothing printed meanwhile.
const maxLookUps = 50

// whereabouts completes what a report says of files Smrit already has: the
// space each document is in, and then only the choices Smrit would take. It
// says how many documents have links left as they were written and how to
// complete them: by resuming the run resume finds, or by overwriting them.
// Smrit is asked about each document matched by text once, about at most
// maxLookUps of them, and the rest are counted; with tools nil it is asked
// nothing.
func whereabouts(ctx context.Context, tools Tools, spaces []plan.Space, files []placed, resume func(left map[string]string) string) Unfinished {
	var un Unfinished
	left, known, over := map[string]string{}, map[string]string{}, map[string]bool{}
	asks := 0
	for _, f := range files {
		m := f.held.Match
		if m == nil {
			continue
		}
		if len(f.held.LinksLeft) > 0 {
			left[f.path] = m.DocumentID
			un.LinksLeft++
		}
		if m.Space != "" {
			continue
		}
		if m.By == "name" {
			// Only a document in the space imported into is matched by name.
			m.Space = f.space
			continue
		}
		where, asked := known[m.DocumentID]
		if !asked && tools != nil && asks == maxLookUps {
			over[m.DocumentID] = true
		} else if !asked && tools != nil {
			asks++
			var err error
			where, err = spaceOf(ctx, tools, spaces, m.DocumentID)
			if err != nil && !errors.As(err, new(*mcp.ToolError)) {
				tools = nil
			}
			known[m.DocumentID] = where
		}
		m.Space = where
	}
	un.NotLookedUp = len(over)
	if un.LinksLeft > 0 {
		un.Resume = resume(left)
	}
	for _, f := range files {
		h := f.held
		if h.Match == nil {
			continue
		}
		if len(h.LinksLeft) > 0 && un.Resume == "" {
			h.Choices = []Choice{overwriteOf(&h.Match.Match)}
		}
		if h.Match.Space == f.space {
			continue
		}
		var takes []Choice
		for _, c := range h.Choices {
			if c.OnMatch != plan.OnMatchOverwrite {
				takes = append(takes, c)
			}
		}
		h.Choices = takes
	}
	return un
}

// spaceOf asks which space a document is in, and answers its slug.
func spaceOf(ctx context.Context, tools Tools, spaces []plan.Space, id string) (string, error) {
	raw, err := tools.Call(ctx, "get_document_metadata", map[string]any{"document_id": id})
	if err != nil {
		return "", err
	}
	var meta struct {
		SpaceID string `json:"space_id"`
	}
	json.Unmarshal(raw, &meta)
	for _, s := range spaces {
		if s.ID == meta.SpaceID {
			return s.Slug, nil
		}
	}
	return plainSentence(meta.SpaceID), nil
}
