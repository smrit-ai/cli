package importer

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"strings"

	"github.com/smrit-ai/cli/internal/plan"
	"github.com/smrit-ai/cli/internal/server"
)

// Held is what a report says of a file that was not written because its text
// is already somewhere: the document in Smrit that has it, or that kept it
// from being imported, and what the plan can say about it. All of it is left
// out for any other file.
type Held struct {
	Match *HeldBy `json:"match,omitempty"`
	// CopyOf is the file of this plan with the same text, imported in this
	// one's place.
	CopyOf string `json:"copy_of,omitempty"`
	// LinksLeft are the plan's files the document in Smrit still names by
	// path, though Smrit has them.
	LinksLeft []string `json:"links_left,omitempty"`
	// Choices are the fields to add to the file's plan entry, one set for
	// each choice. Leaving the file out of the plan is the third.
	Choices []Choice `json:"choices,omitempty"`
}

// HeldBy is a match, the document's address and the space it is in, by its
// slug. Space is empty when Smrit would not say.
type HeldBy struct {
	Match
	Link  string `json:"link"`
	Space string `json:"space"`
}

// Choice is what a plan entry can say about a file Smrit already holds.
type Choice struct {
	OnMatch      string `json:"on_match"`
	DocumentID   string `json:"document_id,omitempty"`
	BaseRevision int    `json:"base_revision,omitempty"`
}

// identical reports whether the document says today what the file says. It
// is the only thing that makes a file one Smrit already has.
func (m *Match) identical() bool {
	return m != nil && m.MatchedRevision != nil && *m.MatchedRevision == m.Revision
}

// heldBy is a match with the document's link. Its space is told later, by
// whereabouts.
func heldBy(m *Match) *HeldBy {
	by := HeldBy{Match: *m, Link: documentLink(m.DocumentID)}
	by.Title = plainSentence(m.Title)
	return &by
}

// ofCopy is the first file's match as its copy says it: the copy's own, so
// that placing one never changes the other. Only a document in the space of
// the first file is matched by name, so that is where it is.
func (by *HeldBy) ofCopy(firstSpace string) *HeldBy {
	if by == nil {
		return nil
	}
	m := *by
	if m.Space == "" && m.By == "name" {
		m.Space = firstSpace
	}
	return &m
}

// held is a refusal's match and the two choices.
func held(m *Match) Held {
	if m == nil {
		return Held{}
	}
	return Held{Match: heldBy(m), Choices: []Choice{{OnMatch: plan.OnMatchNew}, overwriteOf(m)}}
}

func overwriteOf(m *Match) Choice {
	return Choice{OnMatch: plan.OnMatchOverwrite, DocumentID: m.DocumentID, BaseRevision: m.Revision}
}

// documentLink is a document's address as Smrit writes it in a sentence.
func documentLink(id string) string {
	_, host, _ := strings.Cut(server.WebOrigin, "://")
	return host + "/d/" + id
}

// uploadOf is e with the bytes to send and the plan's choice.
func uploadOf(e plan.Entry, body []byte) Upload {
	return Upload{Path: e.Path, Data: body, Type: e.Type, Title: e.Title, Slug: e.Slug,
		OnMatch: e.OnMatch, DocumentID: e.DocumentID, BaseRevision: e.BaseRevision}
}

// withoutChoice is u as a file that makes no choice, which asks Smrit what
// it holds.
func (u Upload) withoutChoice() Upload {
	u.OnMatch, u.DocumentID, u.BaseRevision = "", "", 0
	return u
}

func hashOf(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// blank is what Smrit trims from both ends of a text before it compares.
const blank = " \t\r\n"

// textOf is a document's text as Smrit compares it: without its frontmatter
// and without the blank space around it. A byte order mark is text to Smrit,
// and it reads no frontmatter behind one.
func textOf(b []byte) []byte {
	if first, rest, ok := bytes.Cut(b, []byte("\n")); ok && string(bytes.TrimRight(first, blank)) == "---" {
		for at := rest; len(at) > 0; {
			line, after, _ := bytes.Cut(at, []byte("\n"))
			if string(bytes.TrimRight(line, blank)) == "---" {
				b = after
				break
			}
			at = after
		}
	}
	return bytes.Trim(b, blank)
}

func textHash(b []byte) string { return hashOf(textOf(b)) }
