package lsp

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// Position is an LSP position: a line and a column in UTF-16 code units, both from 0.
type Position struct {
	Line      int `json:"line"`
	Character int `json:"character"`
}

// Range is an LSP range.
type Range struct {
	Start Position `json:"start"`
	End   Position `json:"end"`
}

// TextEdit is an LSP text edit.
type TextEdit struct {
	Range   Range  `json:"range"`
	NewText string `json:"newText"`
}

// offset converts a position to a byte offset in text. A position past the end of a line means the
// end of that line, and a line past the end means the end of the text.
func offset(text string, p Position) int {
	off := 0
	for line := 0; line < p.Line; line++ {
		i := strings.IndexByte(text[off:], '\n')
		if i < 0 {
			return len(text)
		}
		off += i + 1
	}
	units := 0
	for off < len(text) && units < p.Character {
		r, size := utf8.DecodeRuneInString(text[off:])
		if r == '\n' {
			break
		}
		units += len(utf16.Encode([]rune{r}))
		off += size
	}
	return off
}

// ApplyEdits applies non-overlapping edits. Edits that start at the same place are applied in the
// order given, as LSP requires.
func ApplyEdits(text string, edits []TextEdit) (string, error) {
	type span struct {
		start, end, index int
		text              string
	}
	spans := make([]span, len(edits))
	for i, e := range edits {
		s, en := offset(text, e.Range.Start), offset(text, e.Range.End)
		if en < s {
			return "", fmt.Errorf("edit %d ends before it starts", i)
		}
		spans[i] = span{s, en, i, e.NewText}
	}
	slices.SortStableFunc(spans, func(a, b span) int {
		if a.start != b.start {
			return a.start - b.start
		}
		return a.index - b.index
	})
	var b strings.Builder
	last := 0
	for _, s := range spans {
		if s.start < last {
			return "", fmt.Errorf("edits overlap")
		}
		b.WriteString(text[last:s.start])
		b.WriteString(s.text)
		last = s.end
	}
	b.WriteString(text[last:])
	return b.String(), nil
}

// EndOf returns the position after the last character of text.
func EndOf(text string) Position {
	line := strings.Count(text, "\n")
	last := text[strings.LastIndexByte(text, '\n')+1:]
	return Position{Line: line, Character: len(utf16.Encode([]rune(last)))}
}

// ReplaceAll is one edit that replaces the whole of old.
func ReplaceAll(old, new string) TextEdit {
	return TextEdit{Range: Range{End: EndOf(old)}, NewText: new}
}

// workspaceEdit is the part of an LSP WorkspaceEdit that rulebook applies.
type workspaceEdit struct {
	Changes         map[string][]TextEdit `json:"changes"`
	DocumentChanges []json.RawMessage     `json:"documentChanges"`
}

// ApplyWorkspaceEdit applies the edits a WorkspaceEdit makes to uri. Edits to other documents and
// file operations are not supported, because fixes in rulebook are about one document.
func ApplyWorkspaceEdit(text, uri string, raw json.RawMessage) (string, error) {
	var we workspaceEdit
	if err := json.Unmarshal(raw, &we); err != nil {
		return "", err
	}
	// documentChanges, when present, is used instead of changes. Its entries apply one after another.
	if len(we.DocumentChanges) == 0 {
		for k := range we.Changes {
			if k != uri && len(we.Changes[k]) > 0 {
				return "", fmt.Errorf("the edit changes another document (%s)", k)
			}
		}
		return ApplyEdits(text, we.Changes[uri])
	}
	for _, dc := range we.DocumentChanges {
		var tde struct {
			Kind         string `json:"kind"`
			TextDocument struct {
				URI string `json:"uri"`
			} `json:"textDocument"`
			Edits []TextEdit `json:"edits"`
		}
		if err := json.Unmarshal(dc, &tde); err != nil {
			return "", err
		}
		if tde.Kind != "" {
			return "", fmt.Errorf("the edit %ss a file", tde.Kind)
		}
		if tde.TextDocument.URI != uri {
			return "", fmt.Errorf("the edit changes another document (%s)", tde.TextDocument.URI)
		}
		var err error
		if text, err = ApplyEdits(text, tde.Edits); err != nil {
			return "", err
		}
	}
	return text, nil
}
