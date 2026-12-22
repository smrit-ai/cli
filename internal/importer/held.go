package importer

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"strings"

	"github.com/smrit-ai/cli/internal/plan"
	"github.com/smrit-ai/cli/internal/server"
)

// Held is the document in Smrit that kept a file from being imported, and
// what the plan can say about it. Both are left out for any other file.
type Held struct {
	Match *HeldBy `json:"match,omitempty"`
	// Choices are the fields to add to the file's plan entry, one set for
	// each choice. Leaving the file out of the plan is the third.
	Choices []Choice `json:"choices,omitempty"`
}

// HeldBy is a match and the document's address.
type HeldBy struct {
	Match
	Link string `json:"link"`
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

// held is a refusal's match with the document's link and the two choices.
func held(m *Match) Held {
	if m == nil {
		return Held{}
	}
	by := HeldBy{Match: *m, Link: documentLink(m.DocumentID)}
	by.Title = plainSentence(m.Title)
	return Held{Match: &by, Choices: []Choice{
		{OnMatch: plan.OnMatchNew},
		{OnMatch: plan.OnMatchOverwrite, DocumentID: m.DocumentID, BaseRevision: m.Revision},
	}}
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

// textHash is the hash of a document's text as Smrit compares it: without
// its frontmatter and without the blank space around it.
func textHash(b []byte) string {
	const blank = " \t\r\n"
	b = bytes.TrimPrefix(b, []byte("\xef\xbb\xbf"))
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
	return hashOf(bytes.Trim(b, blank))
}

// copyOf is the earlier file of entries that e, refused for reason, repeats:
// one with the same text, which the refusal names. Empty when e was refused
// for anything else.
func (ix *linkIndex) copyOf(e plan.Entry, reason string, entries []plan.Entry) string {
	for _, first := range entries {
		if first.Path == e.Path {
			break
		}
		if first.Space == e.Space && ix.text[first.Path] == ix.text[e.Path] && strings.Contains(reason, first.Path) {
			return first.Path
		}
	}
	return ""
}
