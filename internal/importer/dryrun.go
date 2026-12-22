package importer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"syscall"

	"github.com/smrit-ai/cli/internal/plan"
	"github.com/smrit-ai/cli/internal/scan"
	"github.com/smrit-ai/cli/internal/state"
)

// Actions in a report.
const (
	ActionCreate    = "create"
	ActionUpdate    = "update"
	ActionUnchanged = "unchanged"
	ActionRefused   = "refused"
	ActionExists    = "exists"
)

// Org is the organization the report is about.
type Org = state.Org

// ReportEntry is one planned file and what an import would do with it.
type ReportEntry struct {
	Path     string    `json:"path"`
	Kind     string    `json:"kind"`
	Space    string    `json:"space"`
	Action   string    `json:"action"`
	Reason   string    `json:"reason"`
	Similar  []Similar `json:"similar"`
	TypeFrom string    `json:"type_from"`
	Type     string    `json:"type"`
	Slug     string    `json:"slug"`
	Title    string    `json:"title"`
	// BlankRowsSkipped is how many rows of a CSV had no value in any
	// column and would be left out.
	BlankRowsSkipped int `json:"blank_rows_skipped"`
	// ID is the document in Smrit that holds the file, when one does.
	ID string `json:"id,omitempty"`
	Held
}

// Report is the whole dry run.
type Report struct {
	Organization Org           `json:"organization"`
	Entries      []ReportEntry `json:"entries"`
	Refused      int           `json:"refused"`
	WouldCreate  int           `json:"would_create"`
	WouldUpdate  int           `json:"would_update"`
	Unchanged    int           `json:"unchanged"`
	Exists       int           `json:"exists"`
	Unfinished
}

// Unfinished says how many documents Smrit holds with links into the plan
// left as they were written, and the earlier run that can complete them,
// when this machine has it.
type Unfinished struct {
	LinksLeft int    `json:"links_left"`
	Resume    string `json:"resume,omitempty"`
	// NotLookedUp is how many documents were not asked which space they are
	// in.
	NotLookedUp int `json:"not_looked_up,omitempty"`
}

// Tools is the MCP side the dry run needs.
type Tools interface {
	Call(ctx context.Context, tool string, args map[string]any) (json.RawMessage, error)
	ListTools(ctx context.Context) ([]string, error)
}

// Previewer is the route side the dry run needs. It has no commit.
type Previewer interface {
	Preview(ctx context.Context, space string, batch []Upload) ([]PreviewItem, error)
}

// Input is what DryRun works from.
type Input struct {
	Plan  plan.Plan
	MCP   Tools
	Route Previewer
	// Scan runs the rescan of the plan's root; nil means scan.Run.
	Scan func(ctx context.Context, root string) (scan.Result, error)
	// StateDir and PlanSHA256 are as in RunOptions. The dry run only reads
	// there, to tell which earlier run made what the plan names. Both may be
	// empty.
	StateDir   string
	PlanSHA256 string
}

// prepared is a plan checked against a scan made now and the spaces the
// caller can see: what the dry run and the real run both start from.
type prepared struct {
	org      Org
	spaces   []plan.Space
	res      scan.Result
	entries  []plan.Entry
	refusals []plan.Refusal
}

// prepare checks the plan's root, learns the organization, its spaces and
// tools, rescans the root and validates every entry. It writes nothing. A
// root the scan will not read is refused before any request is made.
func prepare(ctx context.Context, p plan.Plan, tools Tools, scanFn func(ctx context.Context, root string) (scan.Result, error)) (prepared, error) {
	var pr prepared
	if err := scan.CheckRoots([]string{p.Root}, scan.Options{}); err != nil {
		return pr, forImport(err)
	}
	raw, err := tools.Call(ctx, "spaces", nil)
	if err != nil {
		return pr, err
	}
	var sp struct {
		Org    Org          `json:"org"`
		Spaces []plan.Space `json:"spaces"`
	}
	if json.Unmarshal(raw, &sp) != nil {
		return pr, errors.New("Smrit sent an answer this CLI cannot read.")
	}
	pr.org, pr.spaces = sp.Org, sp.Spaces
	names, err := tools.ListTools(ctx)
	if err != nil {
		return pr, err
	}
	if scanFn == nil {
		scanFn = func(ctx context.Context, root string) (scan.Result, error) {
			return scan.Run(ctx, []string{root}, scan.Options{})
		}
	}
	res, err := scanFn(ctx, p.Root)
	if err != nil {
		var re *scan.RefusedError
		var ue *scan.UsageError
		if errors.As(err, &re) || errors.As(err, &ue) {
			return pr, forImport(err)
		}
		if ctx.Err() != nil {
			return pr, err
		}
		return pr, fmt.Errorf("The plan's folder could not be scanned: %v", err)
	}
	pr.res = res
	pr.entries, pr.refusals = plan.Validate(ctx, p, res, sp.Spaces, slices.Contains(names, "create_object"))
	return pr, nil
}

// previewed is one file of a previewed batch: the preview's answer, or the
// sentence saying why the file has none.
type previewed struct {
	Entry   plan.Entry
	Item    PreviewItem
	Refused string
	// SHA256 is the hash of the bytes previewed, and Unlinked the plan files
	// they still named by path.
	SHA256   string
	Unlinked []string
	text     string
}

// choiceUnknown is a file whose plan entry makes a choice, on a server from
// before choices. Sent without it, that server might write over a document.
const choiceUnknown = "This Smrit server does not take on_match yet, so this file was not sent."

// previewBatch reads each file of batch, checking its bytes against the
// rescan, and previews those it could read, with their links rewritten when
// ix is not nil. A refusal of the whole batch by the route refuses each
// file; any other failure is returned.
func previewBatch(ctx context.Context, route Previewer, batch []plan.Entry, ix *linkIndex) ([]previewed, error) {
	out := make([]previewed, len(batch))
	var ups []Upload
	var sent []int
	for i, e := range batch {
		out[i].Entry = e
		data, err := readExact(e)
		if err != nil {
			out[i].Refused = err.Error()
			continue
		}
		if ix != nil {
			data, _, _ = rewriteLinks(data, e.Path, ix)
		}
		out[i].SHA256, out[i].text = hashOf(data), textHash(data)
		ups = append(ups, uploadOf(e, data))
		sent = append(sent, i)
	}
	if len(ups) == 0 {
		return out, nil
	}
	byPath, err := previewItems(ctx, route, batch[0].Space, ups)
	choiceRefused := ""
	var re *RouteError
	if errors.As(err, &re) && re.Status == http.StatusUnprocessableEntity && slices.ContainsFunc(ups, func(u Upload) bool { return u.OnMatch != "" }) {
		// A server from before choices refuses the whole batch for one. Asked
		// without them, its answer says which server it is, and the files
		// that make no choice still get theirs.
		plain := make([]Upload, len(ups))
		for i, u := range ups {
			plain[i] = u.withoutChoice()
		}
		again, err2 := previewItems(ctx, route, batch[0].Space, plain)
		if err2 == nil {
			byPath, err, choiceRefused = again, nil, choiceUnknown
			for _, it := range again {
				if it.SaysMatch {
					choiceRefused = re.Msg
				}
			}
		} else if !errors.As(err2, new(*RouteError)) {
			return nil, err2
		}
	}
	if err != nil {
		if re == nil {
			return nil, err
		}
		for _, i := range sent {
			out[i].Refused = re.Msg
		}
		return out, nil
	}
	var stale []Upload
	for n, i := range sent {
		it, ok := byPath[out[i].Entry.Path]
		switch {
		case ups[n].OnMatch != "" && choiceRefused != "":
			out[i].Refused = choiceRefused
		case !ok:
			out[i].Refused = noAnswer
		default:
			out[i].Item = it
			if action, _ := previewAction(it); action == ActionRefused && it.Match == nil && ups[n].OnMatch == plan.OnMatchOverwrite {
				stale = append(stale, ups[n].withoutChoice())
			}
		}
	}
	if len(stale) == 0 {
		return out, nil
	}
	// A refused overwrite says nothing of the document as it is now. It may
	// already say what the file says, as it does when a plan is run twice.
	now, err := previewItems(ctx, route, batch[0].Space, stale)
	if err != nil {
		if errors.As(err, new(*RouteError)) {
			return out, nil
		}
		return nil, err
	}
	for i := range out {
		m, e := now[out[i].Entry.Path].Match, out[i].Entry
		if m == nil || m.DocumentID != e.DocumentID {
			continue
		}
		if m.identical() {
			out[i].Item.Match, out[i].Item.Reason = m, now[e.Path].Reason
		} else if m.Revision != e.BaseRevision {
			out[i].Item.Match = m
		}
	}
	return out, nil
}

func previewItems(ctx context.Context, route Previewer, space string, ups []Upload) (map[string]PreviewItem, error) {
	items, err := route.Preview(ctx, space, ups)
	if err != nil {
		return nil, err
	}
	byPath := map[string]PreviewItem{}
	for _, it := range items {
		byPath[it.RelativePath] = it
	}
	return byPath, nil
}

// previewAll previews docs batch by batch and learns from the answers the
// id of every document already in Smrit, and which will be created. Then it
// previews again, with links rewritten, only the files whose bytes that
// rewrite changes, and keeps that answer: what a file is reported to do is
// what the bytes the import sends will do. An answer may name a document
// for a file that had none, which changes the files linking to it, so this
// goes on until no file's bytes change. A file Smrit already holds as it is
// on disk is settled at once: nothing will be sent for it.
func previewAll(ctx context.Context, route Previewer, docs []plan.Entry, ix *linkIndex) ([]previewed, error) {
	var all []previewed
	for _, batch := range Batches(docs) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		res, err := previewBatch(ctx, route, batch, nil)
		if err != nil {
			return nil, err
		}
		for i := range res {
			res[i].Unlinked = ix.unlinked(res[i].Entry.Path, true)
		}
		all = append(all, res...)
	}
	at := map[string]int{}
	for i, x := range all {
		at[x.Entry.Path] = i
		ix.text[x.Entry.Path] = x.text
	}
	for _, x := range all {
		ix.learn(x)
	}
	ix.settle(all)
	// Each round but the last gives a file an id, so this many are enough.
	for range docs {
		var again []plan.Entry
		for i, x := range all {
			action, reason := previewAction(x.Item)
			path := x.Entry.Path
			if x.Refused != "" || action == ActionExists || ix.same[path] != "" {
				continue
			}
			alone := false
			if action == ActionRefused && x.Item.Match == nil {
				// Refused for repeating a file that is itself refused since, it
				// is asked about again.
				first := ix.repeats(x.Entry, reason)
				if alone = first != "" && ix.says[first] == ix.says[path]; !alone {
					continue
				}
			}
			if !alone && !ix.linksIntoPlan(path) {
				continue
			}
			data, err := readExact(x.Entry)
			if err != nil {
				all[i].Refused = err.Error()
				continue
			}
			if body, _, _ := rewriteLinks(data, path, ix); alone || hashOf(body) != x.SHA256 {
				again = append(again, x.Entry)
			}
		}
		if len(again) == 0 {
			break
		}
		var changed []previewed
		for _, batch := range Batches(again) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			res, err := previewBatch(ctx, route, batch, ix)
			if err != nil {
				return nil, err
			}
			for i := range res {
				res[i].Unlinked = ix.unlinked(res[i].Entry.Path, false)
			}
			changed = append(changed, res...)
		}
		for _, x := range changed {
			was := &all[at[x.Entry.Path]]
			if x.Refused == "" && x.Item.Match == nil && was.Item.Match != nil && x.Entry.OnMatch == "" {
				// The file as it is on disk is held, by a document that has
				// since changed. Rewriting its links does not settle that.
				x.Item = was.Item
			}
			*was = x
			ix.text[x.Entry.Path] = x.text
		}
		for _, x := range changed {
			ix.learn(x)
		}
		ix.settle(all)
	}
	for i, x := range all {
		if action, reason := previewAction(x.Item); x.Refused == "" && action == ActionRefused && x.Item.Match == nil && ix.same[x.Entry.Path] == "" {
			all[i].Item.Reason = ix.explain(x.Entry, reason)
		}
	}
	return all, nil
}

// learn takes from a file's preview the id a link to it becomes, or that it
// will have one.
func (ix *linkIndex) learn(x previewed) {
	path := x.Entry.Path
	delete(ix.pending, path)
	if x.Refused != "" {
		return
	}
	action, _ := previewAction(x.Item)
	switch {
	case x.Item.Match != nil:
		ix.ids[path] = x.Item.Match.DocumentID
	case action == ActionCreate:
		delete(ix.ids, path)
		ix.pending[path] = true
	case x.Item.DocumentID != "":
		ix.ids[path] = x.Item.DocumentID
	}
}

// previewAction is what a preview item says will happen, with its reason as
// one plain sentence. A file refused because a document says the same today
// is not refused here: it is already in Smrit.
func previewAction(it PreviewItem) (action, reason string) {
	switch it.Action {
	case "create":
		action = ActionCreate
	case "update":
		action = ActionUpdate
	case "unchanged":
		action = ActionUnchanged
	default:
		action = ActionRefused
		if it.Match.identical() {
			action = ActionExists
		}
		if it.Reason == "" {
			it.Reason = "Smrit would not import this file."
		}
	}
	return action, plainSentence(it.Reason)
}

// DryRun previews a plan and writes nothing. It scans the plan's root again
// now and trusts no earlier scan. Documents are sent to the preview route;
// workbooks and objects are checked here, a CSV row by row, and reported as
// create or refused.
func DryRun(ctx context.Context, in Input) (Report, error) {
	var rep Report
	pr, err := prepare(ctx, in.Plan, in.MCP, in.Scan)
	rep.Organization = pr.org
	if err != nil {
		return rep, err
	}
	out := make([]ReportEntry, len(in.Plan.Entries))
	for _, r := range pr.refusals {
		out[r.Index] = ReportEntry{Path: r.Path, Kind: r.Kind, Space: r.Space, Action: ActionRefused, Reason: r.Reason, Similar: []Similar{}}
	}
	var docs []plan.Entry
	for _, e := range pr.entries {
		out[e.Index] = ReportEntry{Path: e.Path, Kind: e.Kind, Space: e.Space, Action: ActionCreate, Similar: []Similar{},
			Type: e.Type, Slug: e.Slug, Title: e.Title}
		r := &out[e.Index]
		switch e.Kind {
		case scan.KindDocument:
			docs = append(docs, e)
		case scan.KindWorkbook:
			// Every row is checked now, as the run checks it before it
			// writes anything.
			_, blank, reason := readWorkbook(e)
			if reason != "" {
				r.Action, r.Reason = ActionRefused, reason
			}
			r.BlankRowsSkipped = blank
		case scan.KindObject:
			if _, ok := objectType(e); !ok {
				r.Action, r.Reason = ActionRefused, objectBadType
			} else if e.Size > MaxObjectBytes {
				r.Action, r.Reason = ActionRefused, objectTooBig
			} else if _, err := readExact(e); err != nil {
				r.Action, r.Reason = ActionRefused, err.Error()
			}
		}
	}
	ix := newLinkIndex(pr)
	ix.readTexts(pr.entries)
	for _, e := range pr.entries {
		// An object the run would store has an id before any document is sent.
		if e.Kind == scan.KindObject && out[e.Index].Action == ActionCreate {
			ix.pending[e.Path] = true
		}
	}
	past := pastRuns(in.StateDir, pr.org.ID, in.Plan.Root, "")
	past.link(pr.entries, ix)
	res, err := previewAll(ctx, in.Route, docs, ix)
	if err != nil {
		return rep, err
	}
	for _, x := range res {
		r := &out[x.Entry.Index]
		if x.Refused != "" {
			r.Action, r.Reason = ActionRefused, x.Refused
			continue
		}
		it := x.Item
		r.Action, r.Reason = previewAction(it)
		fillFromPreview(&r.Type, &r.Slug, &r.Title, &r.TypeFrom, &r.Similar, it)
		if it.Match != nil {
			r.ID = it.Match.DocumentID
		}
		switch first := ix.same[x.Entry.Path]; {
		case first != "":
			r.Action, r.Reason, r.CopyOf, r.ID = ActionExists, ix.copyReason(x.Entry.Path, first), first, ""
		case r.Action == ActionExists:
			r.Match = heldBy(it.Match)
			for _, to := range x.Unlinked {
				id, via := ix.target(to)
				if id != "" || ix.pending[to] || ix.pending[via] || ix.kind[to] != scan.KindDocument {
					r.LinksLeft = append(r.LinksLeft, to)
				}
			}
		case r.Action == ActionRefused:
			r.Held = held(it.Match)
		}
	}
	at, files := map[string]*ReportEntry{}, []placed{}
	for i := range out {
		at[out[i].Path] = &out[i]
	}
	for i := range out {
		if first := at[out[i].CopyOf]; first != nil && out[i].CopyOf != "" {
			out[i].ID, out[i].Match = first.ID, first.Match.ofCopy(first.Space)
		}
		files = append(files, placed{path: out[i].Path, space: out[i].Space, held: &out[i].Held})
	}
	rep.Unfinished = whereabouts(ctx, in.MCP, pr.spaces, files, func(left map[string]string) string { return past.resumable(in.PlanSHA256, left) })
	for _, r := range out {
		switch r.Action {
		case ActionRefused:
			rep.Refused++
		case ActionCreate:
			rep.WouldCreate++
		case ActionUpdate:
			rep.WouldUpdate++
		case ActionUnchanged:
			rep.Unchanged++
		case ActionExists:
			rep.Exists++
		}
	}
	rep.Entries = out
	return rep, nil
}

// fillFromPreview takes what the preview resolved over what the plan said.
func fillFromPreview(typ, slug, title, typeFrom *string, similar *[]Similar, it PreviewItem) {
	if it.Slug != "" {
		*slug = it.Slug
	}
	if it.Type != "" {
		*typ = it.Type
	}
	if it.Title != "" {
		*title = it.Title
	}
	*typeFrom = it.TypeFrom
	if it.Similar != nil {
		*similar = it.Similar
	}
}

// Batches groups document entries by space, then cuts each space's run into
// batches of at most MaxBatchFiles files and MaxBatchBytes bytes, in plan
// order. A single file larger than the byte limit is a batch of its own.
func Batches(entries []plan.Entry) [][]plan.Entry {
	var order []string
	by := map[string][]plan.Entry{}
	for _, e := range entries {
		if _, ok := by[e.Space]; !ok {
			order = append(order, e.Space)
		}
		by[e.Space] = append(by[e.Space], e)
	}
	var out [][]plan.Entry
	for _, sp := range order {
		var cur []plan.Entry
		var size int64
		for _, e := range by[sp] {
			if len(cur) > 0 && (len(cur) >= MaxBatchFiles || size+e.Size > MaxBatchBytes) {
				out = append(out, cur)
				cur, size = nil, 0
			}
			cur = append(cur, e)
			size += e.Size
		}
		if len(cur) > 0 {
			out = append(out, cur)
		}
	}
	return out
}

// readExact reads the file the rescan listed, refusing a link and any file
// whose bytes are not the ones the rescan hashed. It reads at most one byte
// more than the rescan's size, so each kind's own size limit, checked
// before, bounds what it holds.
func readExact(e plan.Entry) ([]byte, error) {
	changed := errors.New("This file changed while it was being read.")
	f, err := os.OpenFile(e.Abs, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, errors.New("This file could not be read.")
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		return nil, errors.New("This file could not be read.")
	}
	data, err := io.ReadAll(io.LimitReader(f, e.Size+1))
	if err != nil {
		return nil, errors.New("This file could not be read.")
	}
	sum := sha256.Sum256(data)
	if int64(len(data)) != e.Size || hex.EncodeToString(sum[:]) != e.SHA256 {
		return nil, changed
	}
	return data, nil
}

// forImport words a scan refusal for smrit import, which shares the scan's
// rules but is not smrit scan.
func forImport(err error) error {
	var re *scan.RefusedError
	var ue *scan.UsageError
	switch {
	case errors.As(err, &re):
		return &scan.RefusedError{Msg: importWords(re.Msg)}
	case errors.As(err, &ue):
		return &scan.UsageError{Msg: importWords(ue.Msg)}
	}
	return err
}

func importWords(s string) string {
	s = strings.ReplaceAll(s, "smrit scan will not scan", "smrit import will not read")
	s = strings.ReplaceAll(s, "smrit scan does not follow", "smrit import does not follow")
	return strings.ReplaceAll(s, "smrit scan", "smrit import")
}
