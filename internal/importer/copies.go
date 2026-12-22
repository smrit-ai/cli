package importer

import (
	"bytes"
	"regexp"
	"strings"

	"github.com/smrit-ai/cli/internal/plan"
	"github.com/smrit-ai/cli/internal/scan"
	"github.com/smrit-ai/cli/internal/state"
)

// notACopy follows Smrit's refusal of a file that reads like another one of
// its batch but whose links lead elsewhere.
const notACopy = ` Its links lead to other files. To import it too, add to its plan entry: "on_match": "new".`

// copyLost is a copy whose first file did not stay in Smrit as it was sent.
const copyLost = "This file has the same text as %s, which could not be imported as it is, so this one was not imported either."

// copyReason says that e is not written because first has its text.
func (ix *linkIndex) copyReason(path, first string) string {
	where := ""
	if s := ix.space[first]; s != ix.space[path] {
		where = ", which is planned for the space " + s
	}
	return "This file has the same text as " + capRunes(first) + where + ", so one document holds both."
}

// readTexts learns what each planned document says once its links are
// complete: its text with every link into the plan replaced by the file it
// leads to. Two files with one such text become one document. Two that read
// the same on disk but whose links lead to different files do not.
func (ix *linkIndex) readTexts(es []plan.Entry) {
	led := *ix
	led.ids, led.pending, led.same = map[string]string{}, nil, nil
	for path := range ix.kind {
		led.ids[path] = path
	}
	for _, e := range es {
		if e.Kind != scan.KindDocument {
			continue
		}
		ix.docs, ix.space[e.Path] = append(ix.docs, e.Path), e.Space
		data, err := readExact(e)
		if err != nil {
			continue
		}
		body, _, _ := rewriteLinks(data, e.Path, &led)
		if text := textOf(body); !isStub(text) {
			ix.says[e.Path] = hashOf(text)
		}
	}
}

// sentText is the hash of the text the import sends for the file at path,
// with every link to a file that has an id, or will get one, written the same
// way. Any other link stays as the file has it, with the #part that a link
// into Smrit would drop. pending are the documents still to be created. It is
// empty for a file that cannot be read.
func (ix *linkIndex) sentText(path string, pending map[string]bool) string {
	led := *ix
	led.ids, led.pending, led.same = map[string]string{}, nil, nil
	for _, l := range ix.links[path] {
		to := l.Resolved
		// A workbook is made after the documents.
		if id, via := ix.target(to); id != "" || pending[to] || pending[via] || ix.kind[to] == scan.KindWorkbook {
			led.ids[to] = to
		}
	}
	data, err := readExact(ix.entry[path])
	if err != nil {
		return ""
	}
	body, _, _ := rewriteLinks(data, path, &led)
	return textHash(body)
}

// heading is a line Smrit takes for a heading.
var heading = regexp.MustCompile(`^ {0,3}#{1,6}([ \t]|$)`)

// isStub reports whether a text is empty or only headings. Files that have
// nothing to do with each other share such a text, so Smrit takes none of
// them for a copy.
func isStub(text []byte) bool {
	for _, line := range bytes.FieldsFunc(text, func(r rune) bool { return r == '\n' || r == '\r' }) {
		if len(bytes.Trim(line, blank)) > 0 && !heading.Match(line) {
			return false
		}
	}
	return true
}

// settle decides from the answers so far which files are copies. Of the
// files with one text, one that Smrit holds already stands for the others,
// or else the first that will be written. A file that makes its own choice,
// or that Smrit holds under its own name, is never a copy.
func (ix *linkIndex) settle(all []previewed) {
	// Two files are one only if they also read the same as they will be sent.
	// Taken before the copies are forgotten, which a link may lead to.
	shared := map[string]int{}
	for _, path := range ix.docs {
		shared[ix.says[path]]++
	}
	text := map[string]string{}
	for _, path := range ix.docs {
		if says := ix.says[path]; says != "" && shared[says] > 1 {
			text[path] = says + ix.sentText(path, ix.pending)
		} else {
			text[path] = says
		}
	}
	clear(ix.same)
	at := map[string]previewed{}
	for _, x := range all {
		at[x.Entry.Path] = x
	}
	stands := map[string]string{}
	for _, held := range []bool{true, false} {
		for _, path := range ix.docs {
			x, asked := at[path]
			action, _ := previewAction(x.Item)
			ok := asked && x.Refused == "" && (action == ActionCreate || action == ActionUpdate)
			if held {
				ok = ix.done[path] || (asked && x.Refused == "" && (action == ActionExists || action == ActionUnchanged))
			}
			if says := text[path]; ok && says != "" && stands[says] == "" {
				stands[says] = path
			}
		}
	}
	for _, x := range all {
		path, m := x.Entry.Path, x.Item.Match
		if x.Refused != "" || x.Entry.OnMatch != "" {
			continue
		}
		action, reason := previewAction(x.Item)
		first := ""
		switch {
		case action == ActionCreate, action == ActionRefused && m != nil && m.By == "text":
			first = stands[text[path]]
		case action == ActionRefused && m == nil:
			if named := ix.repeats(x.Entry, reason); named == "" {
				continue
			} else if text[named] == text[path] {
				first = stands[text[path]]
			} else if len(x.Unlinked) == 0 {
				// Every link was complete when Smrit compared them.
				first = named
			}
		}
		if first != "" && first != path {
			ix.same[path] = first
			delete(ix.ids, path)
			delete(ix.pending, path)
		}
	}
	for path, first := range ix.same {
		if further := ix.same[first]; further != "" {
			ix.same[path] = further
		}
	}
}

// repeats is the earlier file of the plan that e was refused for repeating,
// or empty when it was refused for anything else. Smrit's refusal names it.
func (ix *linkIndex) repeats(e plan.Entry, reason string) string {
	for _, first := range ix.docs {
		if first == e.Path {
			break
		}
		if ix.space[first] == e.Space && ix.text[first] == ix.text[e.Path] && strings.Contains(reason, first) {
			return first
		}
	}
	return ""
}

// explain adds to a refusal for repeating another file what can be done when
// the two are not the same.
func (ix *linkIndex) explain(e plan.Entry, reason string) string {
	if first := ix.repeats(e, reason); first != "" && ix.says[first] != ix.says[e.Path] {
		return reason + notACopy
	}
	return reason
}

// here reports whether Smrit holds what this run was asked to import from
// the file at path.
func (r *runner) here(path string) bool {
	s := r.st.Entries[path]
	return (state.Done(s.Status) || s.Status == state.StatusExists) && s.ID != ""
}

// send commits the files to write, then answers for their copies. When the
// file a copy repeats did not reach Smrit, or reads otherwise than the copy,
// the copy is sent in its place.
func (r *runner) send(lead, copies []plan.Entry) error {
	for {
		for _, batch := range Batches(lead) {
			if err := r.commit(batch); err != nil {
				return err
			}
		}
		lead = nil
		var waiting []plan.Entry
		instead := map[string]string{}
		for _, e := range copies {
			// What was to stand for this file may not have got its links, and
			// then the two no longer read the same.
			first, sent := r.ix.same[e.Path], r.ix.sentText(e.Path, nil)
			switch {
			case r.here(first) && sent == r.ix.sentText(first, nil):
				s := r.st.Entries[first]
				r.record(e, state.EntryState{Kind: e.Kind, SourceSHA256: e.SHA256, Status: state.StatusExists, ID: s.ID,
					Revision: s.Revision, Error: r.ix.copyReason(e.Path, first), Phase: r.st.Phase})
				r.out[e.Index].CopyOf = first
			case instead[sent] == "":
				instead[sent] = e.Path
				delete(r.ix.same, e.Path)
				r.ix.pending[e.Path] = true
				lead = append(lead, e)
			default:
				r.ix.same[e.Path] = instead[sent]
				waiting = append(waiting, e)
			}
		}
		if copies = waiting; len(lead) == 0 {
			return r.save()
		}
	}
}
