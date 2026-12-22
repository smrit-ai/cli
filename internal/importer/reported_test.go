package importer

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/smrit-ai/cli/internal/plan"
	"github.com/smrit-ai/cli/internal/scan"
	"github.com/smrit-ai/cli/internal/state"
)

const oneText = "# Same\n\nOne text.\n"

// dryRunIn is a dry run that can read the runs kept in dir.
func dryRunIn(t *testing.T, f *storeFake, p plan.Plan, dir string) Report {
	t.Helper()
	c := f.client()
	rep, err := DryRun(context.Background(), Input{Plan: p, MCP: c, Route: &Route{MCP: c}, StateDir: dir, PlanSHA256: "planhash"})
	if err != nil {
		t.Fatal(err)
	}
	return rep
}

func dryOf(t *testing.T, rep Report, path string) ReportEntry {
	t.Helper()
	for _, e := range rep.Entries {
		if e.Path == path {
			return e
		}
	}
	t.Fatalf("no entry %s", path)
	return ReportEntry{}
}

// Of two files with one text the first is written, and the second is
// reported as in Smrit, naming the first: in one batch, in two, in two
// spaces, and in the dry run.
func TestACopyIsReportedTheSameEverywhere(t *testing.T) {
	for name, arrange := range map[string]func(p *plan.Plan, root string){
		"one batch": func(*plan.Plan, string) {},
		"two batches": func(p *plan.Plan, root string) {
			var between []plan.PlanEntry
			for i := range MaxBatchFiles {
				path := fmt.Sprintf("n%02d.md", i)
				write(t, root, path, fmt.Sprintf("# N\n\nNumber %d.\n", i))
				between = append(between, docEntry(path))
			}
			p.Entries = append(append(p.Entries[:1:1], between...), p.Entries[1])
		},
		"two spaces": func(p *plan.Plan, root string) { p.Entries[1].Space = "handbook" },
	} {
		t.Run(name, func(t *testing.T) {
			onBoth(t, func(t *testing.T, f *storeFake) {
				root := t.TempDir()
				write(t, root, "first.md", oneText)
				write(t, root, "copy.md", "---\ntype: note\n---\n"+oneText+"\n")
				p := docsPlan(root, "first.md", "copy.md")
				arrange(&p, root)
				dry := dryRun(t, f, p)
				rep := mustRun(t, p, f.opts(t.TempDir()))
				first, c, d := entryOf(t, rep, "first.md"), entryOf(t, rep, "copy.md"), dryOf(t, dry, "copy.md")
				if first.Status != state.StatusCreated || c.Status != state.StatusExists || c.ID != first.ID || c.CopyOf != "first.md" || !strings.Contains(c.Error, "first.md") {
					t.Fatalf("%+v\n%+v", first, c)
				}
				if c.Match == nil || c.Match.Space != "engineering" || c.Match.By != "text" || len(c.Choices) != 0 {
					t.Fatalf("%+v", c.Held)
				}
				if d.Action != ActionExists || d.CopyOf != "first.md" || d.Reason != c.Error || dry.Refused != 0 || dry.Exists != 1 {
					t.Fatalf("%+v", d)
				}
				if rep.Failed+rep.Refused != 0 || rep.Exists != 1 || f.docs["copy"] != nil || f.committed("copy.md") != 0 {
					t.Fatalf("%+v", rep)
				}
				// Run again, both are still there, and nothing is written.
				if !f.choices {
					return
				}
				before := len(f.commits)
				rep = mustRun(t, p, f.opts(t.TempDir()))
				if rep.Refused+rep.Failed+rep.Created != 0 || len(f.commits) != before || rep.LinksLeft != 0 {
					t.Fatalf("%+v", rep)
				}
			})
		})
	}
}

// The file whose text a copy has is not in Smrit, so the copy is imported
// itself rather than called held.
func TestACopyOfAFailedFileIsImportedItself(t *testing.T) {
	root := t.TempDir()
	write(t, root, "first.md", oneText)
	write(t, root, "copy.md", oneText)
	write(t, root, "third.md", oneText)
	f := newChoiceStore(t)
	f.failOnce["first.md"] = "first.md could not be imported"
	rep := mustRun(t, docsPlan(root, "first.md", "copy.md", "third.md"), f.opts(t.TempDir()))
	c, third := entryOf(t, rep, "copy.md"), entryOf(t, rep, "third.md")
	if entryOf(t, rep, "first.md").Status != state.StatusFailed || c.Status != state.StatusCreated || c.CopyOf != "" {
		t.Fatalf("%+v", rep)
	}
	if third.Status != state.StatusExists || third.CopyOf != "copy.md" || third.ID != c.ID {
		t.Fatalf("%+v", third)
	}
}

// The first file's links could not be completed because a person edited its
// document, so Smrit no longer says what the copy says.
func TestACopyIsNotHeldOnceTheFirstFails(t *testing.T) {
	root := t.TempDir()
	write(t, root, "a.md", textA)
	write(t, root, "b.md", textB)
	write(t, root, "copy.md", textA)
	f := newChoiceStore(t)
	n := 0
	f.onCommit = func() {
		if n++; n == 2 {
			f.edit(f.doc("a").ID, "# A\n\nEdited by a person.\n")
		}
	}
	p := docsPlan(root, "a.md", "b.md", "copy.md")
	dir := t.TempDir()
	rep := mustRun(t, p, f.opts(dir))
	if c := entryOf(t, rep, "copy.md"); entryOf(t, rep, "a.md").Status != state.StatusFailed || c.Status != state.StatusFailed || c.CopyOf != "" {
		t.Fatalf("%+v", rep)
	}
}

func TestACopyKeepsItsOwnChoice(t *testing.T) {
	root := t.TempDir()
	write(t, root, "first.md", oneText)
	write(t, root, "copy.md", oneText)
	f := newChoiceStore(t)
	p := docsPlan(root, "first.md", "copy.md")
	p.Entries[1].OnMatch = plan.OnMatchNew
	dry, rep := dryRun(t, f, p), mustRun(t, p, f.opts(t.TempDir()))
	if rep.Created != 2 || entryOf(t, rep, "copy.md").ID == entryOf(t, rep, "first.md").ID || dry.WouldCreate != 2 {
		t.Fatalf("%+v", rep)
	}
}

// Files of headings alone are copies of nothing, as Smrit has it.
func TestFilesOfHeadingsAloneAreNotCopies(t *testing.T) {
	root := t.TempDir()
	write(t, root, "a.md", "# TODO\n")
	write(t, root, "b.md", "# TODO\n")
	f := newChoiceStore(t)
	p := docsPlan(root, "a.md", "b.md")
	if dry, rep := dryRun(t, f, p), mustRun(t, p, f.opts(t.TempDir())); rep.Created != 2 || dry.WouldCreate != 2 {
		t.Fatalf("%+v", rep)
	}
}

// Two files read the same but their links lead to different files, so
// neither stands in for the other.
func TestSameWordsWithOtherLinksAreNotACopy(t *testing.T) {
	root := t.TempDir()
	const index = "# Index\n\nSee [details](details.md).\n"
	for _, dir := range []string{"x", "y"} {
		write(t, root, dir+"/index.md", index)
		write(t, root, dir+"/details.md", "# Details\n\nOf "+dir+".\n")
	}
	f := newChoiceStore(t)
	p := docsPlan(root, "x/index.md", "x/details.md", "y/index.md", "y/details.md")
	dry, rep := dryRun(t, f, p), mustRun(t, p, f.opts(t.TempDir()))
	y, d := entryOf(t, rep, "y/index.md"), dryOf(t, dry, "y/index.md")
	if y.Status == state.StatusExists || d.Action == ActionExists || y.CopyOf+d.CopyOf != "" {
		t.Fatalf("%+v %+v", y, d)
	}
	if y.Status != state.StatusRefused || d.Reason != y.Error || !strings.Contains(y.Error, `"on_match": "new"`) {
		t.Fatalf("%+v %+v", y, d)
	}
	for i := range p.Entries {
		if p.Entries[i].Path == "y/index.md" {
			p.Entries[i].OnMatch = plan.OnMatchNew
		}
	}
	rep = mustRun(t, p, f.opts(t.TempDir()))
	if y := entryOf(t, rep, "y/index.md"); y.Status != state.StatusCreated || !strings.Contains(f.byID(y.ID).Body, entryOf(t, rep, "y/details.md").ID) {
		t.Fatalf("%+v", rep)
	}
}

// interrupted runs p until its link pass, which never happens.
func interrupted(t *testing.T, f *storeFake, p plan.Plan, dir string) string {
	t.Helper()
	n := 0
	f.onCommit = func() { n++; f.deaf = n > 1 }
	first, err := Run(context.Background(), p, f.opts(dir))
	f.onCommit, f.deaf = nil, false
	if err == nil || f.doc("a").Body != textA {
		t.Fatalf("%v %q", err, f.doc("a").Body)
	}
	return first.Run
}

func later(o RunOptions) RunOptions { return at(o, 45) }

// A run stopped before its links were completed leaves documents that a
// fresh run finds as they are on disk. It says so, and which run to resume.
func TestFreshRerunAfterAnInterruptedRunSaysWhatIsLeft(t *testing.T) {
	_, p := linked(t)
	f := newChoiceStore(t)
	dir := t.TempDir()
	run := interrupted(t, f, p, dir)
	dry := dryRunIn(t, f, p, dir)
	rep := mustRun(t, p, later(f.opts(dir)))
	a := entryOf(t, rep, "a.md")
	if rep.Exists != 2 || rep.LinksLeft != 2 || rep.Resume != run || strings.Join(a.LinksLeft, " ") != "b.md" || len(a.Choices) != 0 {
		t.Fatalf("%+v", rep)
	}
	if dry.LinksLeft != 2 || dry.Resume != run || strings.Join(dryOf(t, dry, "a.md").LinksLeft, " ") != "b.md" {
		t.Fatalf("%+v", dry)
	}
	done := mustRun(t, p, resumeOf(f, dir, rep.Resume))
	if done.LinksLeft != 0 || f.doc("a").Body != linkedBody(textA, "b.md", f.doc("b").ID) {
		t.Fatalf("%+v %q", done, f.doc("a").Body)
	}
	// Completed, an ordinary rerun has nothing to say.
	again := mustRun(t, p, at(f.opts(dir), 50))
	if again.LinksLeft != 0 || again.Resume != "" || again.Exists != 2 || again.Failed+again.Refused != 0 {
		t.Fatalf("%+v", again)
	}
}

// With no run to resume, the plan can complete the links itself.
func TestLinksLeftWithNoRunToResumeCanBeOverwritten(t *testing.T) {
	_, p := linked(t)
	f := newChoiceStore(t)
	interrupted(t, f, p, t.TempDir())
	rep := mustRun(t, p, f.opts(t.TempDir()))
	if rep.LinksLeft != 2 || rep.Resume != "" {
		t.Fatalf("%+v", rep)
	}
	for i := range p.Entries {
		c := entryOf(t, rep, p.Entries[i].Path).Choices
		if len(c) != 1 || c[0].OnMatch != plan.OnMatchOverwrite {
			t.Fatalf("%+v", c)
		}
		p.Entries[i].OnMatch, p.Entries[i].DocumentID, p.Entries[i].BaseRevision = c[0].OnMatch, c[0].DocumentID, c[0].BaseRevision
	}
	rep = mustRun(t, p, f.opts(t.TempDir()))
	if rep.LinksLeft != 0 || rep.Updated != 2 || f.doc("a").Body != linkedBody(textA, "b.md", f.doc("b").ID) {
		t.Fatalf("%+v %q", rep, f.doc("a").Body)
	}
}

// A run of another plan cannot be resumed with this one, so it is not named.
func TestResumeIsNamedOnlyForThisPlan(t *testing.T) {
	_, p := linked(t)
	f := newChoiceStore(t)
	dir := t.TempDir()
	interrupted(t, f, p, dir)
	o := later(f.opts(dir))
	o.PlanSHA256 = "another"
	if rep := mustRun(t, p, o); rep.LinksLeft != 2 || rep.Resume != "" {
		t.Fatalf("%+v", rep)
	}
}

// An ordinary rerun of a completed import is a success whatever its
// documents link to: a document, an object, a workbook, a file outside the
// plan or outside the folder.
func TestRerunOfACompletedImportOfEveryKind(t *testing.T) {
	root := t.TempDir()
	write(t, root, "a.md", "# A\n\n[B](b.md) ![pic](p.png) [tasks](tasks.csv) [left](left.md) [out](../out.md)\n")
	write(t, root, "b.md", textB)
	write(t, root, "left.md", "# Left\n\nNot in the plan.\n")
	write(t, root, "p.png", "not really a picture")
	write(t, root, "tasks.csv", "a\nx\n")
	p := docsPlan(root, "a.md", "b.md")
	p.Entries = append(p.Entries, objectEntry("p.png"), plan.PlanEntry{Path: "tasks.csv", Kind: scan.KindWorkbook, Space: "engineering",
		Title: "Tasks", Columns: []plan.Column{{Name: "a", Type: "text"}}})
	f := newChoiceStore(t)
	dir := t.TempDir()
	first := mustRun(t, p, f.opts(dir))
	if first.Created != 4 {
		t.Fatalf("%+v", first)
	}
	dry := dryRunIn(t, f, p, dir)
	rep := mustRun(t, p, later(f.opts(dir)))
	if rep.Refused+rep.Failed+rep.Created+rep.Updated+rep.LinksLeft != 0 {
		t.Errorf("%+v", rep)
	}
	if dry.Refused+dry.LinksLeft != 0 {
		t.Errorf("%+v", dry)
	}
}

// The text may be in a document of another space, or an archived one. The
// report says where, and does not offer what Smrit would refuse.
func TestAMatchInAnotherSpaceIsPlaced(t *testing.T) {
	root := t.TempDir()
	write(t, root, "a.md", "# A\n\nAlpha.\n")
	write(t, root, "b.md", "# B\n\nBravo.\n")
	write(t, root, "here.md", "# C\n\nCharlie.\n")
	f := newChoiceStore(t)
	ida, idb := f.seed("x", "# A\n\nAlpha.\n"), f.seed("y", "# B\n\nBravo.\n")
	f.docs["x"].Space, f.docs["y"].Space = "handbook", "handbook"
	f.edit(idb, "# B\n\nMoved on.\n")
	idc := f.seed("z", "# C\n\nCharlie.\n")
	f.edit(idc, "# C\n\nMoved on.\n")
	p := docsPlan(root, "a.md", "b.md", "here.md")
	dry, rep := dryRun(t, f, p), mustRun(t, p, f.opts(t.TempDir()))
	held := func(path string) []Held {
		return []Held{dryOf(t, dry, path).Held, entryOf(t, rep, path).Held}
	}
	for _, h := range held("a.md") {
		if h.Match == nil || h.Match.DocumentID != ida || h.Match.Space != "handbook" || h.Match.By != "text" || len(h.Choices) != 0 {
			t.Errorf("a: %+v", h)
		}
	}
	for _, h := range held("b.md") {
		if h.Match == nil || h.Match.Space != "handbook" || len(h.Choices) != 1 || h.Choices[0].OnMatch != plan.OnMatchNew {
			t.Errorf("b: %+v", h)
		}
	}
	for _, h := range held("here.md") {
		if h.Match == nil || h.Match.Space != "engineering" || len(h.Choices) != 2 {
			t.Errorf("here: %+v", h)
		}
	}
	// Smrit does not say where: overwriting is not offered.
	f.hideSpace = true
	if h := dryOf(t, dryRun(t, f, p), "b.md").Held; h.Match == nil || h.Match.Space != "" || len(h.Choices) != 1 {
		t.Errorf("unknown: %+v", h)
	}
}

// Nothing in the state directory is written by a dry run.
func TestDryRunLeavesTheStateDirectoryAlone(t *testing.T) {
	_, p := linked(t)
	f := newChoiceStore(t)
	dir := filepath.Join(t.TempDir(), "none")
	dryRunIn(t, f, p, dir)
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("%v", err)
	}
}

// A copy with links of its own, whose first file is in an earlier batch: the
// first has its links completed afterwards, and a resume, a fresh run and a
// dry run all still know the copy for one.
func TestACopyWithLinksStaysOne(t *testing.T) {
	onBoth(t, func(t *testing.T, f *storeFake) {
		root := t.TempDir()
		write(t, root, "a.md", textA)
		write(t, root, "b.md", textB)
		write(t, root, "sub/copy.md", strings.Replace(textA, "(b.md)", "(../b.md)", 1))
		p := docsPlan(root, "a.md", "b.md", "sub/copy.md")
		p.Entries[2].Space = "handbook"
		dir := t.TempDir()
		check := func(rep RunReport) {
			t.Helper()
			if c := entryOf(t, rep, "sub/copy.md"); c.Status != state.StatusExists || c.ID != f.doc("a").ID || rep.Failed+rep.Refused+rep.LinksLeft != 0 || len(f.docs) != 3 {
				t.Fatalf("%+v %v", rep, f.revisions())
			}
		}
		first := mustRun(t, p, f.opts(dir))
		check(first)
		if c := entryOf(t, first, "sub/copy.md"); !strings.Contains(c.Error, "engineering") || c.Match.Space != "engineering" {
			t.Fatalf("%+v", c)
		}
		check(mustRun(t, p, resumeOf(f, dir, first.Run)))
		if !f.choices {
			return
		}
		check(mustRun(t, p, later(f.opts(dir))))
		if dry := dryRunIn(t, f, p, dir); dry.Exists != 3 || dry.Refused+dry.LinksLeft != 0 {
			t.Fatalf("%+v", dry)
		}
	})
}

// A copy may repeat a file that makes a choice, or one already in Smrit.
func TestACopyOfAFileThatChoseOrIsHeld(t *testing.T) {
	root := t.TempDir()
	write(t, root, "copy.md", oneText)
	write(t, root, "first.md", oneText)
	f := newChoiceStore(t)
	old := f.seed("first", "# Same\n\nOld text.\n")
	p := docsPlan(root, "first.md", "copy.md")
	p.Entries[0].OnMatch, p.Entries[0].DocumentID, p.Entries[0].BaseRevision = plan.OnMatchOverwrite, old, 1
	dry, rep := dryRun(t, f, p), mustRun(t, p, f.opts(t.TempDir()))
	if c := entryOf(t, rep, "copy.md"); c.ID != old || c.CopyOf != "first.md" || c.Match.Revision != 2 || dryOf(t, dry, "copy.md").CopyOf != "first.md" {
		t.Fatalf("%+v", rep)
	}
	p.Entries[0].OnMatch, p.Entries[0].DocumentID, p.Entries[0].BaseRevision = "", "", 0
	p.Entries[0], p.Entries[1] = p.Entries[1], p.Entries[0]
	rep = mustRun(t, p, f.opts(t.TempDir()))
	if rep.Exists != 2 || entryOf(t, rep, "copy.md").ID != old {
		t.Fatalf("%+v", rep)
	}
}

// Smrit holds the first file's text only in an earlier revision, so the
// first is refused, and its copy is too: nothing in Smrit says it today.
func TestACopyOfARefusedFileIsNotHeld(t *testing.T) {
	root := t.TempDir()
	write(t, root, "first.md", oneText)
	write(t, root, "copy.md", oneText)
	f := newChoiceStore(t)
	f.edit(f.seed("other", oneText), "# Same\n\nMoved on.\n")
	p := docsPlan(root, "first.md", "copy.md")
	dry, rep := dryRun(t, f, p), mustRun(t, p, f.opts(t.TempDir()))
	if rep.Refused != 2 || rep.Exists != 0 || dry.Refused != 2 {
		t.Fatalf("%+v", rep)
	}
	// Imported as new, the first is in Smrit and the copy is held.
	p.Entries[0].OnMatch = plan.OnMatchNew
	dry, rep = dryRun(t, f, p), mustRun(t, p, f.opts(t.TempDir()))
	if rep.Created != 1 || rep.Exists != 1 || dry.WouldCreate != 1 || dry.Exists != 1 {
		t.Fatalf("%+v", rep)
	}
}

// A finished run is resumed after the first file's document was edited or
// deleted in Smrit: no document holds the copy's text now.
func TestACopyIsNotHeldByARunStateAlone(t *testing.T) {
	for name, change := range map[string]func(f *storeFake){
		"edited":  func(f *storeFake) { f.edit(f.doc("first").ID, "# Same\n\nMoved on.\n") },
		"deleted": func(f *storeFake) { f.mu.Lock(); defer f.mu.Unlock(); delete(f.docs, "first") },
	} {
		t.Run(name, func(t *testing.T) {
			onBoth(t, func(t *testing.T, f *storeFake) {
				root := t.TempDir()
				write(t, root, "first.md", oneText)
				write(t, root, "copy.md", oneText)
				p := docsPlan(root, "first.md", "copy.md")
				dir := t.TempDir()
				first := mustRun(t, p, f.opts(dir))
				change(f)
				c := entryOf(t, mustRun(t, p, resumeOf(f, dir, first.Run)), "copy.md")
				// A server that refuses what it holds keeps the text of an
				// earlier revision out; every other answer is an import.
				want := state.StatusCreated
				if f.choices && name == "edited" {
					want = state.StatusRefused
				}
				if c.Status != want || c.CopyOf != "" {
					t.Fatalf("%+v", c)
				}
			})
		})
	}
}

// Two files differ only in the part of a link that a link into Smrit drops.
// When the linked file fails, both keep their own text, and only the first
// is in Smrit.
func TestACopyWithAnotherAnchorIsSentWhenTheTargetFails(t *testing.T) {
	root := t.TempDir()
	write(t, root, "a.md", "# A\n\nSee [B](b.md#one).\n")
	write(t, root, "b.md", "# B\n\nBravo.\n")
	write(t, root, "c.md", "# A\n\nSee [B](b.md#two).\n")
	write(t, root, "d.md", "# A\n\nSee [B](b.md#two).\n")
	f := newChoiceStore(t)
	f.failOnce["b.md"] = "b.md could not be imported"
	rep := mustRun(t, docsPlan(root, "a.md", "b.md", "c.md", "d.md"), f.opts(t.TempDir()))
	c, d := entryOf(t, rep, "c.md"), entryOf(t, rep, "d.md")
	if c.Status != state.StatusCreated || c.CopyOf != "" || !strings.Contains(f.byID(c.ID).Body, "(b.md#two)") {
		t.Fatalf("%+v", c)
	}
	if d.Status != state.StatusExists || d.CopyOf != "c.md" || d.ID != c.ID {
		t.Fatalf("%+v", d)
	}
}

// The same when the preview already refuses the linked file, so the dry run
// knows.
func TestACopyWithAnotherAnchorIsNotACopyInTheDryRun(t *testing.T) {
	root := t.TempDir()
	write(t, root, "a.md", "# A\n\nSee [B](b.md#one).\n")
	write(t, root, "b.md", "# B\n\nBravo.\n")
	write(t, root, "c.md", "# A\n\nSee [B](b.md#two).\n")
	write(t, root, "d.md", "# A\n\nSee [B](b.md#two).\n")
	f := newChoiceStore(t)
	p := docsPlan(root, "a.md", "b.md", "c.md", "d.md")
	p.Entries[1].OnMatch, p.Entries[1].DocumentID, p.Entries[1].BaseRevision = plan.OnMatchOverwrite, "Doc999999999999999999", 1
	dry, rep := dryRun(t, f, p), mustRun(t, p, f.opts(t.TempDir()))
	if dry.WouldCreate != 2 || dry.Exists != 1 || rep.Created != 2 || rep.Exists != 1 {
		t.Fatalf("%+v\n%+v", dry, rep)
	}
	if dryOf(t, dry, "d.md").CopyOf != "c.md" || entryOf(t, rep, "d.md").CopyOf != "c.md" {
		t.Fatalf("%+v\n%+v", dry, rep)
	}
}

// Smrit keeps a byte order mark as part of the text and reads no frontmatter
// behind it, so two such files with other fields are two texts.
func TestFilesWithAByteOrderMarkAreComparedWhole(t *testing.T) {
	root := t.TempDir()
	const bom = "\xef\xbb\xbf"
	write(t, root, "a.md", bom+"---\ntype: note\n---\n"+oneText)
	write(t, root, "b.md", bom+"---\ntype: reference\n---\n"+oneText)
	f := newChoiceStore(t)
	p := docsPlan(root, "a.md", "b.md")
	if dry, rep := dryRun(t, f, p), mustRun(t, p, f.opts(t.TempDir())); rep.Created != 2 || dry.WouldCreate != 2 {
		t.Fatalf("%+v", rep)
	}
}

// A copy listed before a first file that Smrit holds under its name is told
// where that document is, and the first file keeps what it can say about it.
func TestACopyDoesNotMoveTheMatchOfTheFirst(t *testing.T) {
	root := t.TempDir()
	write(t, root, "a.md", textA)
	write(t, root, "b.md", textB)
	f := newChoiceStore(t)
	interrupted(t, f, docsPlan(root, "a.md", "b.md"), t.TempDir())
	write(t, root, "sub/copy.md", strings.Replace(textA, "(b.md)", "(../b.md)", 1))
	p := docsPlan(root, "sub/copy.md", "a.md", "b.md")
	p.Entries[0].Space = "handbook"
	dry, rep := dryRun(t, f, p), mustRun(t, p, f.opts(t.TempDir()))
	for _, h := range []Held{dryOf(t, dry, "sub/copy.md").Held, entryOf(t, rep, "sub/copy.md").Held} {
		if h.Match == nil || h.Match.Space != "engineering" || len(h.Choices) != 0 {
			t.Errorf("copy: %+v", h.Match)
		}
	}
	for _, h := range []Held{dryOf(t, dry, "a.md").Held, entryOf(t, rep, "a.md").Held} {
		if h.Match == nil || h.Match.Space != "engineering" || len(h.Choices) != 1 || h.Choices[0].OnMatch != plan.OnMatchOverwrite {
			t.Errorf("first: %+v", h)
		}
	}
}

// Each document matched by its text costs a paced request to place, so only
// so many are asked about.
func TestOnlySoManyDocumentsAreLookedUp(t *testing.T) {
	root := t.TempDir()
	f := newChoiceStore(t)
	var paths []string
	for i := range 60 {
		path, body := fmt.Sprintf("n%02d.md", i), fmt.Sprintf("# N\n\nNumber %d.\n", i)
		write(t, root, path, body)
		paths = append(paths, path)
		f.edit(f.seed(fmt.Sprintf("x%02d", i), body), "# N\n\nMoved on.\n")
	}
	p := docsPlan(root, paths...)
	for name, got := range map[string]func() (Unfinished, Held, Held){
		"dry run": func() (Unfinished, Held, Held) {
			rep := dryRun(t, f, p)
			return rep.Unfinished, dryOf(t, rep, "n49.md").Held, dryOf(t, rep, "n50.md").Held
		},
		"run": func() (Unfinished, Held, Held) {
			rep := mustRun(t, p, f.opts(t.TempDir()))
			return rep.Unfinished, entryOf(t, rep, "n49.md").Held, entryOf(t, rep, "n50.md").Held
		},
	} {
		before := len(f.toolCalls("get_document_metadata"))
		un, last, over := got()
		if n := len(f.toolCalls("get_document_metadata")) - before; n != 50 || un.NotLookedUp != 10 {
			t.Errorf("%s: %d looked up, %d not", name, n, un.NotLookedUp)
		}
		if last.Match == nil || last.Match.Space != "engineering" || len(last.Choices) != 2 {
			t.Errorf("%s: %+v", name, last)
		}
		if over.Match == nil || over.Match.Space != "" || len(over.Choices) != 1 || over.Choices[0].OnMatch != plan.OnMatchNew {
			t.Errorf("%s: %+v", name, over)
		}
	}
}
