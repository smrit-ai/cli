package importer

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/smrit-ai/cli/internal/plan"
	"github.com/smrit-ai/cli/internal/state"
)

const (
	textA = "# A\n\nAlpha, see [B](b.md).\n"
	textB = "# B\n\nBravo, see [A](a.md).\n"
)

// linked writes two files that link to each other and plans both.
func linked(t *testing.T) (string, plan.Plan) {
	root := t.TempDir()
	write(t, root, "a.md", textA)
	write(t, root, "b.md", textB)
	return root, docsPlan(root, "a.md", "b.md")
}

func linkedBody(text, target, id string) string {
	return strings.Replace(text, "("+target+")", "(smrit:d:"+id+")", 1)
}

func resumeOf(f *storeFake, dir, run string) RunOptions {
	o := f.opts(dir)
	o.Resume = run
	return o
}

func dryRun(t *testing.T, f *storeFake, p plan.Plan) Report {
	t.Helper()
	c := f.client()
	rep, err := DryRun(context.Background(), Input{Plan: p, MCP: c, Route: &Route{MCP: c}})
	if err != nil {
		t.Fatal(err)
	}
	return rep
}

// sentChoice reports whether any request carried a choice.
func (f *storeFake) sentChoice() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range append(append([]received{}, f.previews...), f.commits...) {
		for _, pe := range r.Plan.Files {
			if pe["on_match"] != "" || pe["document_id"] != "" || pe["base_revision"] != "" {
				return true
			}
		}
	}
	return false
}

func findingFor(rep RunReport, path string) string {
	for _, l := range rep.Links {
		if l.Path == path {
			return l.Reason
		}
	}
	return ""
}

func TestLinkedFolderImportedOnce(t *testing.T) {
	onBoth(t, func(t *testing.T, f *storeFake) {
		_, p := linked(t)
		dir := t.TempDir()
		rep := mustRun(t, p, f.opts(dir))
		a, b := entryOf(t, rep, "a.md"), entryOf(t, rep, "b.md")
		if rep.Created != 2 || rep.Failed+rep.Refused != 0 {
			t.Fatalf("%+v", rep)
		}
		if got := f.doc("a").Body; got != linkedBody(textA, "b.md", b.ID) {
			t.Fatalf("a holds %q", got)
		}
		if got := f.doc("b").Body; got != linkedBody(textB, "a.md", a.ID) {
			t.Fatalf("b holds %q", got)
		}
		run, err := state.LoadRun(dir, rep.Run)
		if err != nil {
			t.Fatal(err)
		}
		if !f.choices {
			if f.sentChoice() || run.Entries["a.md"].Revision != 0 {
				t.Fatalf("an older server was sent a choice, or a revision was made up: %+v", run.Entries["a.md"])
			}
			return
		}
		last := f.commits[len(f.commits)-1].Plan.Files[0]
		if last["on_match"] != "overwrite" || last["document_id"] != a.ID || last["base_revision"] != "1" {
			t.Fatalf("link pass sent %v", last)
		}
		if run.Entries["a.md"].Revision != 2 {
			t.Fatalf("state %+v", run.Entries["a.md"])
		}
	})
}

func TestLinkedFolderImportedAgain(t *testing.T) {
	onBoth(t, func(t *testing.T, f *storeFake) {
		_, p := linked(t)
		first := mustRun(t, p, f.opts(t.TempDir()))
		before, commits, maps := f.revisions(), len(f.commits), len(f.toolCalls("create_document"))
		dir := t.TempDir()
		again := mustRun(t, p, f.opts(dir))
		want := state.StatusUnchanged
		if f.choices {
			want = state.StatusExists
			if len(f.commits) != commits || len(f.toolCalls("create_document")) != maps || again.Exists != 2 {
				t.Fatalf("the second run wrote something: %+v", again)
			}
		}
		for _, e := range again.Entries {
			if e.Status != want || e.ID != entryOf(t, first, e.Path).ID {
				t.Errorf("%+v", e)
			}
		}
		if again.Refused+again.Failed+again.Created+again.Updated != 0 || len(again.Links) != 0 {
			t.Fatalf("%+v", again)
		}
		after := f.revisions()
		if len(after) != len(before) {
			t.Fatalf("%v then %v", before, after)
		}
		for slug, n := range before {
			if after[slug] != n {
				t.Errorf("%s went from %d to %d", slug, n, after[slug])
			}
		}
		rep := dryRun(t, f, p)
		if f.choices && (rep.Exists != 2 || rep.Refused != 0) || !f.choices && rep.Unchanged != 2 {
			t.Fatalf("dry run %+v", rep)
		}
		if run, _ := state.LoadRun(dir, again.Run); f.choices && run.Entries["a.md"].Revision != 2 {
			t.Fatalf("state %+v", run.Entries["a.md"])
		}
	})
}

// The same folder planned into another space is held by its text alone. A
// file whose only revision has its links rewritten is recognised once the
// files it links to are.
func TestLinkedFolderHeldInAnotherSpace(t *testing.T) {
	root := t.TempDir()
	write(t, root, "a.md", "# A\n\nAlpha.\n")
	write(t, root, "b.md", "# B\n\nBravo, see [A](a.md).\n")
	write(t, root, "c.md", "# C\n\nCharlie, see [B](b.md).\n")
	f := newChoiceStore(t)
	p := docsPlan(root, "a.md")
	ida := entryOf(t, mustRun(t, p, f.opts(t.TempDir())), "a.md").ID
	p = docsPlan(root, "a.md", "b.md")
	idb := entryOf(t, mustRun(t, p, f.opts(t.TempDir())), "b.md").ID
	p = docsPlan(root, "a.md", "b.md", "c.md")
	idc := entryOf(t, mustRun(t, p, f.opts(t.TempDir())), "c.md").ID
	for i := range p.Entries {
		p.Entries[i].Space = "handbook"
	}
	commits := len(f.commits)
	rep := mustRun(t, p, f.opts(t.TempDir()))
	if rep.Exists != 3 || len(f.commits) != commits {
		t.Fatalf("%+v", rep)
	}
	for path, id := range map[string]string{"a.md": ida, "b.md": idb, "c.md": idc} {
		if entryOf(t, rep, path).ID != id {
			t.Errorf("%+v", entryOf(t, rep, path))
		}
	}
}

func TestLostAnswerThenResume(t *testing.T) {
	onBoth(t, func(t *testing.T, f *storeFake) {
		_, p := linked(t)
		f.loseAnswer["a.md"] = true
		dir := t.TempDir()
		first, err := Run(context.Background(), p, f.opts(dir))
		if err == nil || len(f.docs) != 2 {
			t.Fatalf("%v %v", err, f.revisions())
		}
		rep := mustRun(t, p, resumeOf(f, dir, first.Run))
		a, b := entryOf(t, rep, "a.md"), entryOf(t, rep, "b.md")
		if f.doc("a").Body != linkedBody(textA, "b.md", b.ID) || f.doc("b").Body != linkedBody(textB, "a.md", a.ID) {
			t.Fatalf("a %q b %q", f.doc("a").Body, f.doc("b").Body)
		}
		if rep.Failed+rep.Refused != 0 || f.docs["a-2"] != nil {
			t.Fatalf("%+v", rep)
		}
		// This run made both, so they are its own to retire.
		if f.choices && (a.Status != state.StatusCreated || b.Status != state.StatusCreated) {
			t.Fatalf("%+v %+v", a, b)
		}
	})
}

// The bytes of a lost batch had some links rewritten and some not, a form
// no preview of the file shows. The run makes them again to ask.
func TestLostAnswerOfHalfLinkedBatchThenResume(t *testing.T) {
	onBoth(t, func(t *testing.T, f *storeFake) {
		root := t.TempDir()
		write(t, root, "first.md", "# First\n\nOne.\n")
		write(t, root, "a.md", "# A\n\nSee [first](first.md) and [B](b.md).\n")
		write(t, root, "b.md", "# B\n\nBravo.\n")
		p := docsPlan(root, "first.md", "a.md", "b.md")
		p.Entries[1].Space, p.Entries[2].Space = "handbook", "handbook"
		f.loseAnswer["a.md"] = true
		dir := t.TempDir()
		first, err := Run(context.Background(), p, f.opts(dir))
		if err == nil {
			t.Fatal("no error")
		}
		rep := mustRun(t, p, resumeOf(f, dir, first.Run))
		want := "# A\n\nSee [first](smrit:d:" + f.doc("first").ID + ") and [B](smrit:d:" + f.doc("b").ID + ").\n"
		if f.doc("a").Body != want || rep.Failed+rep.Refused != 0 {
			t.Fatalf("a %q, %+v", f.doc("a").Body, rep)
		}
	})
}

func TestLostAnswerOfLinkPassThenResume(t *testing.T) {
	onBoth(t, func(t *testing.T, f *storeFake) {
		_, p := linked(t)
		n := 0
		f.onCommit = func() {
			if n++; n == 2 {
				f.mu.Lock()
				f.loseAnswer["a.md"] = true
				f.mu.Unlock()
			}
		}
		dir := t.TempDir()
		first, err := Run(context.Background(), p, f.opts(dir))
		if err == nil || f.doc("a").Revisions != 2 {
			t.Fatalf("%v %v", err, f.revisions())
		}
		rep := mustRun(t, p, resumeOf(f, dir, first.Run))
		if rep.Created != 2 || rep.Failed+rep.Refused != 0 || f.doc("a").Revisions != 2 || f.doc("b").Revisions != 2 {
			t.Fatalf("%+v %v", rep, f.revisions())
		}
	})
}

// The answer is lost and a person edits the document before the resume.
func TestLostAnswerThenEditThenResumeKeepsTheEdit(t *testing.T) {
	_, p := linked(t)
	f := newChoiceStore(t)
	f.loseAnswer["a.md"] = true
	dir := t.TempDir()
	first, _ := Run(context.Background(), p, f.opts(dir))
	f.edit(f.doc("a").ID, "# A\n\nEdited by a person.\n")
	rep := mustRun(t, p, resumeOf(f, dir, first.Run))
	a := entryOf(t, rep, "a.md")
	if f.doc("a").Body != "# A\n\nEdited by a person.\n" || a.Status != state.StatusRefused || a.Match == nil || !a.Match.EditedSinceImport {
		t.Fatalf("%q %+v", f.doc("a").Body, a)
	}
}

func TestLostAnswerOfNewThenResumeMakesNoSecondCopy(t *testing.T) {
	root := t.TempDir()
	write(t, root, "a.md", "# A\n\nThe new text.\n")
	f := newChoiceStore(t)
	f.seed("a", "# A\n\nThe old text.\n")
	p := docsPlan(root, "a.md")
	p.Entries[0].OnMatch = plan.OnMatchNew
	f.loseAnswer["a.md"] = true
	dir := t.TempDir()
	first, err := Run(context.Background(), p, f.opts(dir))
	if err == nil || len(f.docs) != 2 {
		t.Fatalf("%v %v", err, f.revisions())
	}
	rep := mustRun(t, p, resumeOf(f, dir, first.Run))
	if e := entryOf(t, rep, "a.md"); len(f.docs) != 2 || e.Status != state.StatusExists || e.ID != f.doc("a-2").ID {
		t.Fatalf("%v %+v", f.revisions(), e)
	}

	// Lost before Smrit wrote anything, it is sent again.
	delete(f.docs, "a-2")
	mustRun(t, p, resumeOf(f, dir, first.Run))
	if f.docs["a-2"] == nil {
		t.Fatalf("%v", f.revisions())
	}
}

func TestLostAnswerOfOverwriteThenResume(t *testing.T) {
	root := t.TempDir()
	write(t, root, "a.md", "# A\n\nThe new text, see [B](b.md).\n")
	write(t, root, "b.md", "# B\n\nBravo.\n")
	f := newChoiceStore(t)
	id := f.seed("a", "# A\n\nThe old text.\n")
	p := docsPlan(root, "a.md", "b.md")
	p.Entries[0].OnMatch, p.Entries[0].DocumentID, p.Entries[0].BaseRevision = plan.OnMatchOverwrite, id, 1
	f.loseAnswer["a.md"] = true
	dir := t.TempDir()
	first, err := Run(context.Background(), p, f.opts(dir))
	if err == nil {
		t.Fatal("no error")
	}
	rep := mustRun(t, p, resumeOf(f, dir, first.Run))
	want := "# A\n\nThe new text, see [B](smrit:d:" + f.doc("b").ID + ").\n"
	if e := entryOf(t, rep, "a.md"); e.Status != state.StatusUpdated || f.doc("a").Body != want || f.doc("a").Revisions != 3 {
		t.Fatalf("%+v %+v", e, f.doc("a"))
	}
}

func TestEditBetweenThePassesSurvives(t *testing.T) {
	_, p := linked(t)
	f := newChoiceStore(t)
	const edited = "# A\n\nEdited by a person.\n"
	n := 0
	f.onCommit = func() {
		if n++; n == 2 {
			f.edit(f.doc("a").ID, edited)
		}
	}
	dir := t.TempDir()
	rep := mustRun(t, p, f.opts(dir))
	a := entryOf(t, rep, "a.md")
	if f.doc("a").Body != edited || a.Status != state.StatusFailed || a.ID != f.doc("a").ID {
		t.Fatalf("%q %+v", f.doc("a").Body, a)
	}
	if !strings.Contains(a.Error, "edited in Smrit") || a.Match == nil || a.Match.Revision != 2 || len(a.Choices) != 2 {
		t.Fatalf("%+v", a)
	}
	if b := entryOf(t, rep, "b.md"); b.Status != state.StatusCreated || f.doc("b").Body != linkedBody(textB, "a.md", a.ID) {
		t.Fatalf("%+v %q", b, f.doc("b").Body)
	}
	// Carried on, it is still not a success and the edit still stands.
	rep = mustRun(t, p, resumeOf(f, dir, rep.Run))
	if a := entryOf(t, rep, "a.md"); f.doc("a").Body != edited || a.Status != state.StatusRefused || a.ID == "" {
		t.Fatalf("%q %+v", f.doc("a").Body, a)
	}
}

// A file the link pass could not finish for another reason is finished by a
// resume: the document is still as this run wrote it.
func TestResumeFinishesAFailedLinkPass(t *testing.T) {
	onBoth(t, func(t *testing.T, f *storeFake) {
		_, p := linked(t)
		n := 0
		f.onCommit = func() {
			if n++; n == 2 {
				f.mu.Lock()
				f.failOnce["a.md"] = "a.md could not be imported"
				f.mu.Unlock()
			}
		}
		dir := t.TempDir()
		rep := mustRun(t, p, f.opts(dir))
		if a := entryOf(t, rep, "a.md"); a.Status != state.StatusFailed || a.Error != "a.md could not be imported" {
			t.Fatalf("%+v", a)
		}
		rep = mustRun(t, p, resumeOf(f, dir, rep.Run))
		if a := entryOf(t, rep, "a.md"); !state.Done(a.Status) || f.doc("a").Body != linkedBody(textA, "b.md", f.doc("b").ID) {
			t.Fatalf("%+v %q", a, f.doc("a").Body)
		}
	})
}

func TestChangedFile(t *testing.T) {
	onBoth(t, func(t *testing.T, f *storeFake) {
		root, p := linked(t)
		first := mustRun(t, p, f.opts(t.TempDir()))
		ida := entryOf(t, first, "a.md").ID
		write(t, root, "a.md", "# A\n\nChanged on disk.\n")
		write(t, root, "c.md", "# C\n\nCharlie, see [A](a.md).\n")
		p.Entries = append(p.Entries, docEntry("c.md"))
		held := f.doc("a").Body
		dry := dryRun(t, f, p)
		rep := mustRun(t, p, f.opts(t.TempDir()))
		a := entryOf(t, rep, "a.md")
		if f.doc("c").Body != "# C\n\nCharlie, see [A](smrit:d:"+ida+").\n" {
			t.Fatalf("c holds %q", f.doc("c").Body)
		}
		if !f.choices {
			if a.Status != state.StatusUpdated {
				t.Fatalf("%+v", a)
			}
			return
		}
		if f.doc("a").Body != held || a.Status != state.StatusRefused || a.ID != ida || rep.Refused != 1 || rep.Exists != 1 || rep.Created != 1 {
			t.Fatalf("%+v", rep)
		}
		want := []Choice{{OnMatch: "new"}, {OnMatch: "overwrite", DocumentID: ida, BaseRevision: 2}}
		for _, h := range []Held{a.Held, dry.Entries[0].Held} {
			if h.Match == nil || h.Match.Link != "smrit.ai/d/"+ida || h.Match.Revision != 2 || len(h.Choices) != 2 || h.Choices[0] != want[0] || h.Choices[1] != want[1] {
				t.Fatalf("%+v", h)
			}
		}
		if dry.Refused != 1 || dry.Exists != 1 || dry.WouldCreate != 1 {
			t.Fatalf("%+v", dry)
		}
	})
}

// A file changed after its import is refused by the run's own resume, which
// still knows the document as the one it made.
func TestResumeWithChangedFile(t *testing.T) {
	root, p := linked(t)
	f := newChoiceStore(t)
	dir := t.TempDir()
	first := mustRun(t, p, f.opts(dir))
	held := f.revisions()
	write(t, root, "a.md", "# A\n\nChanged on disk.\n")
	rep := mustRun(t, p, resumeOf(f, dir, first.Run))
	if a := entryOf(t, rep, "a.md"); a.Status != state.StatusRefused || f.doc("a").Revisions != held["a"] || rep.Map != first.Map {
		t.Fatalf("%+v", a)
	}
	if len(f.toolCalls("update_document")) != 0 {
		t.Fatal("the import map lost a document this run made")
	}
	write(t, root, "a.md", textA)
	rep = mustRun(t, p, resumeOf(f, dir, first.Run))
	if a := entryOf(t, rep, "a.md"); a.Status != state.StatusCreated {
		t.Fatalf("%+v", a)
	}
}

func TestPlanWithNew(t *testing.T) {
	onBoth(t, func(t *testing.T, f *storeFake) {
		_, p := linked(t)
		old := f.seed("a", "# A\n\nAnother text.\n")
		p.Entries[0].OnMatch = plan.OnMatchNew
		dry := dryRun(t, f, p)
		rep := mustRun(t, p, f.opts(t.TempDir()))
		a, b := entryOf(t, rep, "a.md"), entryOf(t, rep, "b.md")
		if f.byID(old).Body != "# A\n\nAnother text.\n" {
			t.Fatalf("the document already there was written: %q", f.byID(old).Body)
		}
		if b.Status != state.StatusCreated {
			t.Fatalf("%+v", b)
		}
		if !f.choices {
			// The older server would write over the document already there.
			if a.Status != state.StatusRefused || !strings.Contains(a.Error, "does not take") || dry.Entries[0].Action != ActionRefused ||
				f.committed("a.md") != 0 || dry.Entries[1].Action != ActionCreate {
				t.Fatalf("%+v %+v", a, dry.Entries)
			}
			return
		}
		if a.Status != state.StatusCreated || a.ID == old || f.byID(a.ID).Body != linkedBody(textA, "b.md", b.ID) || dry.WouldCreate != 2 {
			t.Fatalf("%+v %+v", a, dry)
		}
	})
}

func TestPlanWithOverwrite(t *testing.T) {
	onBoth(t, func(t *testing.T, f *storeFake) {
		_, p := linked(t)
		old := f.seed("other", "# A\n\nAnother text.\n")
		p.Entries[0].OnMatch, p.Entries[0].DocumentID, p.Entries[0].BaseRevision = plan.OnMatchOverwrite, old, 1
		rep := mustRun(t, p, f.opts(t.TempDir()))
		a, b := entryOf(t, rep, "a.md"), entryOf(t, rep, "b.md")
		if b.Status != state.StatusCreated {
			t.Fatalf("%+v", b)
		}
		if !f.choices {
			if a.Status != state.StatusRefused || f.byID(old).Revisions != 1 || f.committed("a.md") != 0 {
				t.Fatalf("%+v", a)
			}
			return
		}
		if a.Status != state.StatusUpdated || a.ID != old || f.byID(old).Body != linkedBody(textA, "b.md", b.ID) {
			t.Fatalf("%+v %q", a, f.byID(old).Body)
		}
	})
}

// A plan that chose overwrite names a revision its own first run moved past.
// Run again it finds its text there, and a document that moved on since is
// named with its revision now.
func TestPlanWithOverwriteRunAgain(t *testing.T) {
	_, p := linked(t)
	f := newChoiceStore(t)
	id := f.seed("a", "# A\n\nAnother text.\n")
	p.Entries[0].OnMatch, p.Entries[0].DocumentID, p.Entries[0].BaseRevision = plan.OnMatchOverwrite, id, 1
	mustRun(t, p, f.opts(t.TempDir()))
	before := f.revisions()
	rep := mustRun(t, p, f.opts(t.TempDir()))
	if rep.Exists != 2 || f.revisions()["a"] != before["a"] || f.revisions()["b"] != before["b"] {
		t.Fatalf("%+v", rep)
	}
	f.edit(id, "# A\n\nEdited by a person.\n")
	rep = mustRun(t, p, f.opts(t.TempDir()))
	a := entryOf(t, rep, "a.md")
	if a.Status != state.StatusRefused || !strings.Contains(a.Error, "has changed since the revision you named") ||
		a.Match == nil || a.Choices[1].BaseRevision != before["a"]+1 || f.doc("a").Body != "# A\n\nEdited by a person.\n" {
		t.Fatalf("%+v", a)
	}
}

func TestTwoOverwritesOfOneDocument(t *testing.T) {
	_, p := linked(t)
	f := newChoiceStore(t)
	id := f.seed("other", "# Other\n\nText.\n")
	for i := range p.Entries {
		p.Entries[i].OnMatch, p.Entries[i].DocumentID, p.Entries[i].BaseRevision = plan.OnMatchOverwrite, id, 1
	}
	rep := mustRun(t, p, f.opts(t.TempDir()))
	if b := entryOf(t, rep, "b.md"); b.Status != state.StatusRefused || !strings.Contains(b.Error, "a.md overwrites") {
		t.Fatalf("%+v", b)
	}
	if a := entryOf(t, rep, "a.md"); a.Status != state.StatusUpdated {
		t.Fatalf("%+v", a)
	}
}

// Of two files with one text only the first is written. A link to it goes to
// the first, which says the same, and the report says so.
func TestLinkToACopyGoesToTheFirst(t *testing.T) {
	root := t.TempDir()
	write(t, root, "a.md", "# A\n\nSee [copy](copy.md).\n")
	write(t, root, "first.md", "# Same\n\nOne text.\n")
	f := newChoiceStore(t)
	p := docsPlan(root, "a.md", "first.md", "copy.md")
	write(t, root, "copy.md", "# Same\n\nOne text.\n\n")
	rep := mustRun(t, p, f.opts(t.TempDir()))
	c := entryOf(t, rep, "copy.md")
	if c.Status != state.StatusExists || !strings.Contains(c.Error, "same text as first.md") {
		t.Fatalf("%+v", c)
	}
	if want := "# A\n\nSee [copy](smrit:d:" + f.doc("first").ID + ").\n"; f.doc("a").Body != want {
		t.Fatalf("a holds %q", f.doc("a").Body)
	}
	if got := findingFor(rep, "a.md"); !strings.Contains(got, "first.md") || !strings.Contains(got, "same text") {
		t.Fatalf("%+v", rep.Links)
	}
}

// Smrit holds a file with its links as written, from somewhere other than
// this run. It is there, so nothing is written, and the link is reported.
func TestHeldWithLinksAsWritten(t *testing.T) {
	_, p := linked(t)
	f := newChoiceStore(t)
	f.seed("a", textA)
	rep := mustRun(t, p, f.opts(t.TempDir()))
	if a := entryOf(t, rep, "a.md"); a.Status != state.StatusExists || f.doc("a").Revisions != 1 {
		t.Fatalf("%+v", a)
	}
	if got := findingFor(rep, "a.md"); !strings.Contains(got, "as it was written") {
		t.Fatalf("%+v", rep.Links)
	}
}

// run010 is a run file as smrit 0.1.0 wrote it, stopped before its link pass.
func run010(t *testing.T, dir, root string, a, b string) string {
	id := "20261109T143005Z-a1b2c3"
	raw := `{
  "id": "` + id + `",
  "root": "` + root + `",
  "org": {"id": "AbCdEfGhIjKlMnOpQrStU", "name": "Acme", "slug": "acme"},
  "plan_sha256": "planhash",
  "plan": {"version": 1, "root": "` + root + `", "entries": [
    {"path": "a.md", "kind": "document", "space": "engineering", "type": "decision"},
    {"path": "b.md", "kind": "document", "space": "engineering", "type": "decision"}]},
  "entries": {
    "a.md": {"kind": "document", "source_sha256": "` + sum(textA) + `", "sent_sha256": "` + sum(textA) + `", "status": "created", "id": "` + a + `", "phase": "documents"},
    "b.md": {"kind": "document", "source_sha256": "` + sum(textB) + `", "sent_sha256": "` + sum(textB) + `", "status": "created", "id": "` + b + `", "phase": "documents"}},
  "phase": "links"
}
`
	os.MkdirAll(filepath.Join(dir, "runs"), 0o700)
	if err := os.WriteFile(filepath.Join(dir, "runs", id+".json"), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestRunFileOf010Resumes(t *testing.T) {
	onBoth(t, func(t *testing.T, f *storeFake) {
		root, p := linked(t)
		a, b := f.seed("a", textA), f.seed("b", textB)
		dir := t.TempDir()
		rep := mustRun(t, p, resumeOf(f, dir, run010(t, dir, root, a, b)))
		if rep.Created != 2 || rep.Failed+rep.Refused != 0 {
			t.Fatalf("%+v", rep)
		}
		if f.doc("a").Body != linkedBody(textA, "b.md", b) || f.doc("b").Body != linkedBody(textB, "a.md", a) {
			t.Fatalf("a %q b %q", f.doc("a").Body, f.doc("b").Body)
		}
	})
}

func TestRunFileOf010KeepsAnEdit(t *testing.T) {
	root, p := linked(t)
	f := newChoiceStore(t)
	a, b := f.seed("a", textA), f.seed("b", textB)
	f.edit(a, "# A\n\nEdited by a person.\n")
	dir := t.TempDir()
	rep := mustRun(t, p, resumeOf(f, dir, run010(t, dir, root, a, b)))
	if e := entryOf(t, rep, "a.md"); e.Status != state.StatusFailed || f.doc("a").Body != "# A\n\nEdited by a person.\n" {
		t.Fatalf("%+v %q", e, f.doc("a").Body)
	}
	if e := entryOf(t, rep, "b.md"); e.Status != state.StatusCreated || f.doc("b").Revisions != 2 {
		t.Fatalf("%+v", e)
	}
}

func TestCommitItemTellsAnOlderServerByTheMissingKey(t *testing.T) {
	for raw, want := range map[string]bool{
		`{"relative_path":"a.md","status":"created","document_id":"x"}`:                 false,
		`{"relative_path":"a.md","status":"failed","document_id":null,"revision":null}`: true,
		`{"relative_path":"a.md","status":"created","document_id":"x","revision":1}`:    true,
	} {
		var it CommitItem
		if err := json.Unmarshal([]byte(raw), &it); err != nil || it.SaysRevision != want || it.RelativePath != "a.md" {
			t.Errorf("%s: %+v %v", raw, it, err)
		}
	}
}
