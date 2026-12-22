package importer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"time"

	"github.com/smrit-ai/cli/internal/plan"
	"github.com/smrit-ai/cli/internal/scan"
	"github.com/smrit-ai/cli/internal/state"
)

// Importer is the route side a real run needs: preview, then commit.
type Importer interface {
	Previewer
	Commit(ctx context.Context, space string, batch []Upload) ([]CommitItem, error)
}

// RunOptions is what Run works with besides the plan.
type RunOptions struct {
	MCP   Tools
	Route Importer
	// Scan runs the rescan of the plan's root; nil means scan.Run.
	Scan func(ctx context.Context, root string) (scan.Result, error)
	// StateDir is the state directory; runs are kept in its runs folder.
	StateDir string
	// PlanSHA256 is the hash of the plan file's bytes. A resume refuses a
	// plan whose hash differs from the one the run recorded.
	PlanSHA256 string
	// Resume is the id of a run to carry on; empty starts a new one.
	Resume string
	// Now and Random make the run id; nil means the real ones.
	Now    func() time.Time
	Random io.Reader
	// Began, when set, is told the organization and the run id once both
	// are known, before anything is written to Smrit.
	Began func(org Org, run string)

	// trove and uploadHTTP stand in for the compiled file store origin and
	// the upload client in this package's tests only; nothing outside the
	// package can set them, so a real run always uses server.TroveOrigin.
	trove      string
	uploadHTTP *http.Client
}

// RunEntry is what the run did with one plan entry.
type RunEntry struct {
	Path     string    `json:"path"`
	Kind     string    `json:"kind"`
	Space    string    `json:"space"`
	Status   string    `json:"status"` // created, updated, unchanged, exists, failed, refused, skipped, pending
	ID       string    `json:"id"`
	Error    string    `json:"error"`
	Type     string    `json:"type"`
	TypeFrom string    `json:"type_from"`
	Slug     string    `json:"slug"`
	Title    string    `json:"title"`
	Similar  []Similar `json:"similar"`
	// BlankRowsSkipped is how many rows of a CSV had no value in any
	// column and were left out.
	BlankRowsSkipped int `json:"blank_rows_skipped"`
	Held
}

// RunReport is a whole run.
type RunReport struct {
	Organization Org    `json:"organization"`
	Run          string `json:"run"`
	// Map is the import map document's id; MapError says why there is
	// none, or why it was not brought up to date.
	Map       string        `json:"map"`
	MapError  string        `json:"map_error"`
	Entries   []RunEntry    `json:"entries"`
	Links     []LinkFinding `json:"links"`
	Created   int           `json:"created"`
	Updated   int           `json:"updated"`
	Unchanged int           `json:"unchanged"`
	Exists    int           `json:"exists"`
	Failed    int           `json:"failed"`
	Refused   int           `json:"refused"`
	Skipped   int           `json:"skipped"`
	Unfinished
}

// Sentences of a run.
const (
	// statusPending is an entry the run had not reached when it stopped.
	statusPending = "pending"
	hashMismatch  = "The bytes Smrit received differ from the bytes sent."
	noAnswer      = "Smrit gave no answer for this file."
	editedSince   = "This document was edited in Smrit after this run wrote it, so the edit was kept and the file's links were not completed."
)

// runner is one run in progress.
type runner struct {
	ctx  context.Context
	o    RunOptions
	p    plan.Plan
	pr   prepared
	st   *state.Run
	out  []RunEntry
	docs []plan.Entry
	ix   *linkIndex
	// findings are each document's link findings from its last rewrite.
	findings map[string][]LinkFinding
	mapError string
	// past are this folder's other runs on this machine.
	past past
}

// Run imports a plan: objects, documents, workbooks, a second pass for the
// links to documents the run created, and the import map. It validates
// exactly as DryRun does, against a scan of the root made now, and every
// entry it does not import is in the report with its reason. The run state
// is saved after every result, so a run that stops can be resumed; the
// returned report carries the run id even with an error.
func Run(ctx context.Context, p plan.Plan, o RunOptions) (RunReport, error) {
	var rep RunReport
	pr, err := prepare(ctx, p, o.MCP, o.Scan)
	rep.Organization = pr.org
	if err != nil {
		return rep, err
	}
	r := &runner{ctx: ctx, o: o, p: p, pr: pr, out: make([]RunEntry, len(p.Entries)),
		findings: map[string][]LinkFinding{}, ix: newLinkIndex(pr)}
	r.ix.readTexts(pr.entries)
	unlock, err := r.begin()
	if err != nil {
		return rep, err
	}
	defer unlock()
	rep.Run = r.st.ID
	if o.Began != nil {
		o.Began(pr.org, r.st.ID)
	}
	r.past = pastRuns(o.StateDir, pr.org.ID, p.Root, r.st.ID)
	err = r.all()
	return r.report(rep, err == nil), err
}

func (r *runner) all() error {
	for _, x := range r.pr.refusals {
		// A file Smrit already holds from this run stays done, with its id,
		// even when the folder no longer has it as it was: the import map
		// keeps it, and a link to it still resolves.
		if s, ok := r.st.Entries[x.Path]; ok && state.Done(s.Status) && s.ID != "" {
			msg := x.Reason + " Smrit keeps what this run imported earlier."
			if !r.ix.exists[x.Path] {
				msg = "This file is no longer in the folder, so it was not checked again. Smrit keeps what this run imported."
			}
			r.out[x.Index] = RunEntry{Path: x.Path, Kind: x.Kind, Space: x.Space, Status: s.Status, ID: s.ID, Error: msg, Similar: []Similar{}}
			r.ix.kind[x.Path], r.ix.ids[x.Path] = s.Kind, s.ID
			continue
		}
		r.out[x.Index] = RunEntry{Path: x.Path, Kind: x.Kind, Space: x.Space, Status: state.StatusRefused, Error: x.Reason, Similar: []Similar{}}
		r.st.Entries[x.Path] = state.EntryState{Kind: x.Kind, Status: state.StatusRefused, Error: x.Reason}
	}
	var objects, workbooks []plan.Entry
	for _, e := range r.pr.entries {
		r.out[e.Index] = RunEntry{Path: e.Path, Kind: e.Kind, Space: e.Space, Status: statusPending, Type: e.Type, Slug: e.Slug, Title: e.Title, Similar: []Similar{}}
		switch e.Kind {
		case scan.KindDocument:
			r.docs = append(r.docs, e)
		case scan.KindObject:
			objects = append(objects, e)
		case scan.KindWorkbook:
			workbooks = append(workbooks, e)
		}
		// An id the run already holds is a link target before anything is
		// sent; a workbook's is its describing document's.
		if s, ok := r.st.Entries[e.Path]; ok && (state.Done(s.Status) || s.Status == state.StatusExists) && s.ID != "" {
			r.ix.ids[e.Path] = s.ID
		}
	}
	steps := []struct {
		phase string
		do    func() error
	}{
		{state.PhaseObjects, func() error { return r.objects(objects) }},
		{state.PhaseDocuments, r.documents},
		{state.PhaseWorkbooks, func() error { return r.workbooks(workbooks) }},
		{state.PhaseLinks, r.linkPass},
		{state.PhaseMap, r.importMap},
	}
	for _, s := range steps {
		if err := r.ctx.Err(); err != nil {
			return err
		}
		r.st.Phase = s.phase
		if err := r.save(); err != nil {
			return err
		}
		if err := s.do(); err != nil {
			return err
		}
	}
	r.st.Phase = state.PhaseFinished
	return r.save()
}

// documents previews every batch first, so every target that already
// exists in Smrit has its id before anything is sent, previews again the
// files whose links that changes, as the dry run does, then commits each
// batch with its links rewritten.
func (r *runner) documents() error {
	r.past.link(r.pr.entries, r.ix)
	var todo, kept []plan.Entry
	for _, e := range r.docs {
		if r.alreadyDone(e) {
			r.ix.done[e.Path] = true
			kept = append(kept, e)
			continue
		}
		todo = append(todo, e)
	}
	todo, err := r.recover(todo)
	if err != nil {
		return err
	}
	if err := r.confirm(kept, todo); err != nil {
		return err
	}
	res, err := previewAll(r.ctx, r.o.Route, todo, r.ix)
	if err != nil {
		return err
	}
	var alive, copies []plan.Entry
	for _, x := range res {
		e := x.Entry
		if x.Refused != "" {
			r.refuse(e, x.Refused)
			continue
		}
		o := &r.out[e.Index]
		fillFromPreview(&o.Type, &o.Slug, &o.Title, &o.TypeFrom, &o.Similar, x.Item)
		if r.ix.same[e.Path] != "" {
			copies = append(copies, e)
			continue
		}
		switch action, reason := previewAction(x.Item); action {
		case ActionExists:
			r.exists(e, x.Item.Match, reason, x.SHA256, x.Unlinked)
			continue
		case ActionRefused:
			r.refuseHeld(e, reason, x.Item.Match)
			continue
		}
		alive = append(alive, e)
	}
	if err := r.save(); err != nil {
		return err
	}
	if err := r.send(alive, copies); err != nil {
		return err
	}
	// What is still pending did not get an id: a link to it stays as written.
	clear(r.ix.pending)
	return nil
}

// alreadyDone carries a resumed entry Smrit already holds, unless its bytes
// on disk changed since.
func (r *runner) alreadyDone(e plan.Entry) bool {
	s, ok := r.st.Entries[e.Path]
	if !ok || !state.Done(s.Status) || s.SourceSHA256 != e.SHA256 || s.ID == "" {
		return false
	}
	o := &r.out[e.Index]
	o.Status, o.ID = s.Status, s.ID
	return true
}

// confirm asks Smrit about the files an earlier try of this run imported
// that a file still to import repeats. The run state says only what was
// written, and the document may have been edited or deleted since. A file
// whose document no longer says what was sent stands for no copy.
func (r *runner) confirm(kept, todo []plan.Entry) error {
	repeated := map[string]bool{}
	for _, e := range todo {
		if says := r.ix.says[e.Path]; says != "" && e.OnMatch == "" {
			repeated[says] = true
		}
	}
	bytesOf := map[string][]byte{}
	var ask []plan.Entry
	for _, e := range kept {
		if !repeated[r.ix.says[e.Path]] {
			continue
		}
		delete(r.ix.done, e.Path)
		data, err := readExact(e)
		if err != nil {
			continue
		}
		bytesOf[e.Path], _, _ = rewriteLinks(data, e.Path, r.ix.without(r.st.Entries[e.Path].Unlinked))
		ask = append(ask, e)
	}
	for _, batch := range Batches(ask) {
		items, err := r.lookUp(batch, bytesOf)
		if err != nil {
			return err
		}
		for _, e := range batch {
			it, id := items[e.Path], r.st.Entries[e.Path].ID
			// An older server names no match, and says unchanged.
			if it.Match.identical() && it.Match.DocumentID == id || it.Match == nil && it.Action == "unchanged" && it.DocumentID == id {
				r.ix.done[e.Path] = true
			}
		}
	}
	return nil
}

// linkPass rewrites again every done document that links into the plan,
// with every id now known, and sends only those whose bytes differ from the
// ones Smrit holds. It keeps nothing in memory between runs: a target whose
// id arrived in this run, in an earlier one, or whose answer was lost and
// came back on resume as unchanged, is all the same to it.
func (r *runner) linkPass() error {
	var again []plan.Entry
	for _, e := range r.docs {
		s := r.st.Entries[e.Path]
		if state.Done(s.Status) && s.SourceSHA256 == e.SHA256 && r.ix.linksIntoPlan(e.Path) {
			again = append(again, e)
		}
		if s.Status == state.StatusExists {
			if err := r.heldLinks(e, s); err != nil {
				r.refuse(e, err.Error())
			}
		}
	}
	for _, batch := range Batches(again) {
		if err := r.commit(batch); err != nil {
			return err
		}
	}
	for _, e := range r.docs {
		if first := r.out[e.Index].CopyOf; first != "" && !r.here(first) {
			r.record(e, state.EntryState{Kind: e.Kind, SourceSHA256: e.SHA256, Status: state.StatusFailed, Error: fmt.Sprintf(copyLost, capRunes(first)), Phase: r.st.Phase})
			r.out[e.Index].CopyOf = ""
		}
	}
	return r.save()
}

// heldLinks reports the links of a document that was already in Smrit. Its
// links are as they were when it was matched, and nothing is written to it.
func (r *runner) heldLinks(e plan.Entry, s state.EntryState) error {
	data, err := readExact(e)
	if err != nil {
		return err
	}
	var stay []LinkFinding
	for _, l := range r.ix.links[e.Path] {
		if id, _ := r.ix.target(l.Resolved); id != "" && !l.External && slices.Contains(s.Unlinked, l.Resolved) {
			stay = append(stay, LinkFinding{Path: e.Path, Target: capRunes(l.Target),
				Reason: "Smrit already holds this file with this link as it was written, and nothing was written to it."})
			if left := &r.out[e.Index].LinksLeft; !slices.Contains(*left, l.Resolved) {
				*left = append(*left, l.Resolved)
			}
		}
	}
	if stay == nil {
		_, stay, _ = rewriteLinks(data, e.Path, r.ix)
	}
	r.findings[e.Path] = stay
	return nil
}

// recover finds the files an earlier try of this run sent and never heard
// about, or could not finish, that Smrit holds exactly as they were sent. It
// asks with the very bytes sent, links and all, so a document is taken for
// this run's own only when it still says what this run wrote. It returns
// the entries still to import. An older server answers with no match, and
// every entry goes on as before.
func (r *runner) recover(es []plan.Entry) ([]plan.Entry, error) {
	bytesOf := map[string][]byte{}
	var ask []plan.Entry
	for _, e := range es {
		s := r.st.Entries[e.Path]
		if s.SentSHA256 == "" || s.SourceSHA256 != e.SHA256 || state.Done(s.Status) {
			continue
		}
		data, err := readExact(e)
		if err != nil {
			continue
		}
		if body, _, _ := rewriteLinks(data, e.Path, r.ix.without(s.Unlinked)); hashOf(body) == s.SentSHA256 {
			bytesOf[e.Path] = body
			ask = append(ask, e)
		}
	}
	found := map[string]bool{}
	for _, batch := range Batches(ask) {
		items, err := r.lookUp(batch, bytesOf)
		if err != nil {
			return nil, err
		}
		for _, e := range batch {
			m, s := items[e.Path].Match, r.st.Entries[e.Path]
			if !m.identical() {
				continue
			}
			status := ""
			switch {
			case s.Status == state.StatusExists:
				status = state.StatusExists
			case s.ID == m.DocumentID && s.Revision == m.Revision:
				status = state.StatusCreated
			case s.Status != statusPending:
			case e.OnMatch == "" && m.By == "name" && m.Revision == 1 && !m.EditedSinceImport:
				status = state.StatusCreated
			case e.OnMatch == plan.OnMatchOverwrite && m.DocumentID == e.DocumentID && m.Revision == e.BaseRevision+1:
				status = state.StatusUpdated
			case e.OnMatch == plan.OnMatchNew && m.By == "name":
				// It may be the copy this run made or one from before. Either
				// way another is not made, and it is not called this run's.
				status = state.StatusExists
			}
			if status == "" {
				continue
			}
			if status == state.StatusCreated && e.OnMatch == plan.OnMatchOverwrite {
				status = state.StatusUpdated
			}
			found[e.Path], r.ix.done[e.Path] = true, true
			r.ix.ids[e.Path] = m.DocumentID
			if status == state.StatusExists {
				_, reason := previewAction(items[e.Path])
				r.exists(e, m, reason, s.SentSHA256, s.Unlinked)
				continue
			}
			r.record(e, state.EntryState{Kind: e.Kind, SourceSHA256: e.SHA256, SentSHA256: s.SentSHA256, Unlinked: s.Unlinked,
				Status: status, ID: m.DocumentID, Revision: m.Revision, Phase: r.st.Phase})
		}
	}
	var rest []plan.Entry
	for _, e := range es {
		if !found[e.Path] {
			rest = append(rest, e)
		}
	}
	return rest, nil
}

// lookUp asks what Smrit holds of these bytes, with no choice made, and
// writes nothing. A refusal of the whole batch is no answer.
func (r *runner) lookUp(es []plan.Entry, bytesOf map[string][]byte) (map[string]PreviewItem, error) {
	var ups []Upload
	for _, e := range es {
		ups = append(ups, uploadOf(e, bytesOf[e.Path]).withoutChoice())
	}
	items, err := previewItems(r.ctx, r.o.Route, es[0].Space, ups)
	if errors.As(err, new(*RouteError)) {
		return nil, nil
	}
	return items, err
}

// commit reads each file of batch, rewrites its links with the ids known
// now and commits it. In the link pass a file whose rewritten bytes are the
// ones already sent is not sent again, and any other names the document and
// the revision this run last wrote, so a server that takes choices writes
// over nothing else. What an older server is sent is as it always was.
func (r *runner) commit(batch []plan.Entry) error {
	if err := r.ctx.Err(); err != nil {
		return err
	}
	links := r.st.Phase == state.PhaseLinks
	var ups []Upload
	var sent []plan.Entry
	bodies := map[string][]byte{}
	unlinked := map[string][]string{}
	for _, e := range batch {
		data, err := readExact(e)
		if err != nil {
			if links {
				r.fail(e, err.Error())
			} else {
				r.refuse(e, err.Error())
			}
			continue
		}
		body, finds, _ := rewriteLinks(data, e.Path, r.ix)
		r.findings[e.Path] = finds
		prev := r.st.Entries[e.Path]
		if links && hashOf(body) == prev.SentSHA256 {
			continue
		}
		bodies[e.Path], unlinked[e.Path] = body, r.ix.unlinked(e.Path, false)
		r.ix.text[e.Path] = textHash(body)
		up := uploadOf(e, body)
		if links {
			up = up.withoutChoice()
			if prev.Revision > 0 {
				up.OnMatch, up.DocumentID, up.BaseRevision = plan.OnMatchOverwrite, prev.ID, prev.Revision
			}
		} else if !state.Done(prev.Status) {
			// Kept before it is sent, so a resume knows what may be there if
			// the answer never comes.
			prev.Kind, prev.SourceSHA256, prev.SentSHA256, prev.Unlinked = e.Kind, e.SHA256, hashOf(body), unlinked[e.Path]
			prev.Status, prev.Error, prev.Phase = statusPending, "", r.st.Phase
			r.st.Entries[e.Path] = prev
		}
		ups = append(ups, up)
		sent = append(sent, e)
	}
	if err := r.save(); err != nil || len(ups) == 0 {
		return err
	}
	items, err := r.o.Route.Commit(r.ctx, batch[0].Space, ups)
	if err != nil {
		var re *RouteError
		if !errors.As(err, &re) {
			return err
		}
		for _, e := range sent {
			r.fail(e, re.Msg)
		}
		return r.save()
	}
	byPath := map[string]CommitItem{}
	for _, it := range items {
		byPath[it.RelativePath] = it
	}
	done := func(e plan.Entry, status, id string, revision int) {
		if prev := r.st.Entries[e.Path].Status; links && state.Done(prev) && (prev == state.StatusCreated || status == state.StatusUnchanged) {
			status = prev
		}
		r.ix.ids[e.Path] = id
		delete(r.ix.pending, e.Path)
		r.record(e, state.EntryState{Kind: e.Kind, SourceSHA256: e.SHA256, SentSHA256: hashOf(bodies[e.Path]), Unlinked: unlinked[e.Path],
			Status: status, ID: id, Revision: revision, Phase: r.st.Phase})
	}
	var again, refused []plan.Entry
	for _, e := range sent {
		it, ok := byPath[e.Path]
		prev := r.st.Entries[e.Path]
		msg := plainSentence(it.Error)
		if msg == "" {
			msg = "Smrit could not import this file."
		}
		switch {
		case !ok:
			r.fail(e, noAnswer)
		case state.Done(it.Status) && it.ReceivedSHA256 != hashOf(bodies[e.Path]):
			r.failWithID(e, hashMismatch, it.DocumentID)
		case state.Done(it.Status) && it.DocumentID == "":
			r.fail(e, noAnswer)
		case state.Done(it.Status):
			done(e, it.Status, it.DocumentID, it.Revision)
		case links && prev.Revision == 0 && it.SaysRevision && prev.Status == state.StatusCreated:
			// The server that made this document said no revision, and this
			// one refuses to write over it unnamed. A document is made at
			// revision 1, so anything later is somebody else's.
			prev.Revision = 1
			r.st.Entries[e.Path] = prev
			again = append(again, e)
		case links && it.Match.identical() && it.Match.DocumentID == prev.ID:
			done(e, prev.Status, prev.ID, it.Match.Revision)
		case links && it.Match != nil:
			r.fail(e, msg)
			r.out[e.Index].Held = held(it.Match)
		case links:
			r.fail(e, msg)
			refused = append(refused, e)
			// The state it had is needed below, to tell why.
			r.st.Entries[e.Path] = prev
		case it.Match.identical():
			r.exists(e, it.Match, msg, hashOf(bodies[e.Path]), unlinked[e.Path])
		case it.Match != nil:
			r.refuseHeld(e, msg, it.Match)
		default:
			r.fail(e, r.ix.explain(e, msg))
		}
	}
	if len(refused) > 0 {
		// Refused, the document may hold these bytes already, from a try
		// whose answer was lost, or a person may have edited it since.
		now, err := r.lookUp(refused, bodies)
		if err != nil {
			return err
		}
		for _, e := range refused {
			prev, m := r.st.Entries[e.Path], now[e.Path].Match
			switch {
			case m == nil || m.DocumentID != prev.ID || prev.Revision == 0:
				r.fail(e, r.out[e.Index].Error)
			case m.identical():
				done(e, prev.Status, prev.ID, m.Revision)
			case m.Revision != prev.Revision:
				r.fail(e, editedSince)
				r.out[e.Index].Held = held(m)
			default:
				r.fail(e, r.out[e.Index].Error)
			}
		}
	}
	if err := r.save(); err != nil || len(again) == 0 {
		return err
	}
	return r.commit(again)
}

// exists records a file whose text is a document's text today. Nothing is
// written for it, and it is not this run's to retire, unless this run made
// that document.
func (r *runner) exists(e plan.Entry, m *Match, reason, sha string, unlinked []string) {
	status := state.StatusExists
	if prev := r.st.Entries[e.Path]; state.Done(prev.Status) && prev.ID == m.DocumentID {
		status, reason = prev.Status, ""
	} else {
		r.out[e.Index].Match = heldBy(m)
	}
	r.ix.ids[e.Path] = m.DocumentID
	delete(r.ix.pending, e.Path)
	r.record(e, state.EntryState{Kind: e.Kind, SourceSHA256: e.SHA256, SentSHA256: sha, Unlinked: unlinked,
		Status: status, ID: m.DocumentID, Revision: m.Revision, Error: reason, Phase: r.st.Phase})
}

// refuseHeld refuses a file and names the document that holds it, if one
// does. A document this run made earlier stays the run's own: only the file
// changed, and its record still says which bytes were imported.
func (r *runner) refuseHeld(e plan.Entry, reason string, m *Match) {
	prev := r.st.Entries[e.Path]
	r.refuse(e, reason)
	if m == nil {
		return
	}
	r.ix.ids[e.Path] = m.DocumentID
	delete(r.ix.pending, e.Path)
	s := r.st.Entries[e.Path]
	s.ID = m.DocumentID
	r.record(e, s)
	r.out[e.Index].Held = held(m)
	if state.Done(prev.Status) {
		r.st.Entries[e.Path] = prev
	}
}

func (r *runner) refuse(e plan.Entry, reason string) {
	r.record(e, state.EntryState{Kind: e.Kind, SourceSHA256: e.SHA256, Status: state.StatusRefused, Error: reason, Phase: r.st.Phase})
}

func (r *runner) fail(e plan.Entry, reason string) { r.failWithID(e, reason, "") }

// failWithID marks e failed. The id Smrit gave, or the one the run held, is
// kept for a person to find the document by; a failed entry is never done.
// A link to it uses that id: the document is in Smrit, whatever it holds.
// What the run last sent stays on record too, so a resume can tell whether
// the document is still as this run wrote it.
func (r *runner) failWithID(e plan.Entry, reason, id string) {
	prev := r.st.Entries[e.Path]
	if id == "" {
		id = prev.ID
	}
	if id != "" {
		r.ix.ids[e.Path] = id
	}
	r.record(e, state.EntryState{Kind: e.Kind, SourceSHA256: e.SHA256, SentSHA256: prev.SentSHA256, Unlinked: prev.Unlinked,
		Status: state.StatusFailed, ID: id, Revision: prev.Revision, Error: reason, Phase: r.st.Phase})
}

func (r *runner) record(e plan.Entry, s state.EntryState) {
	r.st.Entries[e.Path] = s
	o := &r.out[e.Index]
	o.Status, o.ID, o.Error = s.Status, s.ID, s.Error
}

// report is the run as it stands. whole is false when the run stopped, and
// then Smrit is asked nothing more.
func (r *runner) report(rep RunReport, whole bool) RunReport {
	at, files := map[string]*RunEntry{}, []placed{}
	for i := range r.out {
		at[r.out[i].Path] = &r.out[i]
	}
	for i := range r.out {
		o := &r.out[i]
		if first := at[o.CopyOf]; first != nil && o.CopyOf != "" {
			if o.Match = first.Match.ofCopy(first.Space); o.Match == nil {
				revision := r.st.Entries[first.Path].Revision
				o.Match = heldBy(&Match{DocumentID: first.ID, Title: first.Title, Revision: revision, By: "text", MatchedRevision: &revision})
				o.Match.Space = first.Space
			}
		}
		files = append(files, placed{path: o.Path, space: o.Space, held: &o.Held})
	}
	var ask Tools
	if whole {
		ask = r.o.MCP
	}
	rep.Unfinished = whereabouts(r.ctx, ask, r.pr.spaces, files, func(left map[string]string) string { return r.past.resumable(r.o.PlanSHA256, left) })
	rep.Map, rep.MapError = r.st.Map, r.mapError
	rep.Entries = r.out
	rep.Links = []LinkFinding{}
	for _, e := range r.out {
		switch e.Status {
		case state.StatusCreated:
			rep.Created++
		case state.StatusUpdated:
			rep.Updated++
		case state.StatusUnchanged:
			rep.Unchanged++
		case state.StatusExists:
			rep.Exists++
		case state.StatusFailed:
			rep.Failed++
		case state.StatusRefused:
			rep.Refused++
		case state.StatusSkipped:
			rep.Skipped++
		}
		if e.Kind == scan.KindDocument && e.Status != state.StatusRefused {
			rep.Links = append(rep.Links, r.findings[e.Path]...)
		}
	}
	return rep
}

var timeNow = time.Now
