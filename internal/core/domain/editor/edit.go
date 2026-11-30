package editor

import (
	"bytes"
	"errors"
	"fmt"
	"strings"

	"github.com/avero-it/sie/internal/core/domain/buffer"
	"github.com/avero-it/sie/internal/core/domain/history"
	"github.com/rivo/uniseg"
)

// Undo-coalescing keys: consecutive edits with the same key and no cursor
// movement in between form one undo step.
const (
	keyType      = "type"
	keyBackspace = "backspace"
	keyDelete    = "delete"
	keyReplace   = "replace-all"
	keyTrim      = "trim"
	keyTrimLead  = "trimLead"
	keyIndent    = "indent"
)

// Insert replaces each selection with text. Line breaks in text (LF, CRLF
// or lone CR) are normalized to the document's line ending. Typing single
// graphemes coalesces into one undo step; pastes and newlines are their own
// step.
func (d *Document) Insert(text string) error {
	return d.forEachCursor(func() error { return d.insert(text) })
}

func (d *Document) insert(text string) error {
	norm := d.normalizeEOL(text)
	start, end := d.sel.Range()
	key := ""
	if d.sel.Empty() && !strings.ContainsAny(norm, "\r\n") && uniseg.GraphemeClusterCount(norm) == 1 {
		key = keyType
	}
	return d.replace(start, end, norm, Cursor(start+len(norm)), key)
}

// InsertNewline inserts a line break at each cursor and copies the current
// line's leading whitespace (auto-indent).
func (d *Document) InsertNewline() error {
	return d.forEachCursor(d.insertNewline)
}

func (d *Document) insertNewline() error {
	start, _ := d.sel.Range()
	line := d.lineOf(start)
	text := d.Line(line)
	indent := len(text) - len(strings.TrimLeft(string(text), " \t"))
	ls, _ := d.lineRange(line)
	indent = min(indent, start-ls)
	return d.insert(string(d.eol.Bytes()) + string(text[:indent]))
}

// Backspace deletes each selection, or the grapheme (or line break) before
// each cursor.
func (d *Document) Backspace() error {
	return d.forEachCursor(d.backspace)
}

func (d *Document) backspace() error {
	if !d.sel.Empty() {
		return d.deleteSelection()
	}
	off := d.sel.Head
	prev := d.prevPos(off)
	if prev == off {
		return nil
	}
	return d.replace(prev, off, "", Cursor(prev), keyBackspace)
}

// DeleteForward deletes each selection, or the grapheme (or line break)
// after each cursor.
func (d *Document) DeleteForward() error {
	return d.forEachCursor(d.deleteForward)
}

func (d *Document) deleteForward() error {
	if !d.sel.Empty() {
		return d.deleteSelection()
	}
	off := d.sel.Head
	next := d.nextPos(off)
	if next == off {
		return nil
	}
	return d.replace(off, next, "", Cursor(off), keyDelete)
}

// DeleteSelection removes the selected text of every selection as one
// undo step.
func (d *Document) DeleteSelection() error {
	return d.forEachCursor(d.deleteSelection)
}

func (d *Document) deleteSelection() error {
	start, end := d.sel.Range()
	if start == end {
		return nil
	}
	return d.replace(start, end, "", Cursor(start), "")
}

// DeleteToLineEnd deletes from the cursor to the end of its line; at the end
// of a line it deletes the line break instead, joining the next line. The
// selection is ignored and collapses to the cursor.
func (d *Document) DeleteToLineEnd() error {
	off := d.sel.Head
	_, end := d.lineRange(d.lineOf(off))
	if off >= end {
		end = d.nextPos(off) // the line break, or nothing on the last line
	}
	if end == off {
		d.sel = Cursor(off)
		return nil
	}
	return d.replace(off, end, "", Cursor(off), "")
}

// DeleteLine deletes the lines touched by the selection, including their
// line break, and puts the cursor at the start of the following line.
func (d *Document) DeleteLine() error {
	first, last := d.selectedLines()
	start, end := d.lineStart(first), d.lineStart(last+1)
	cursor := start
	if last == d.LineCount()-1 && first > 0 {
		// No line after the block: remove the line break before it instead.
		_, start = d.lineRange(first - 1)
		cursor = d.lineStart(first - 1)
	}
	if start == end {
		return nil
	}
	return d.replace(start, end, "", Cursor(cursor), "")
}

// DuplicateLine copies the lines touched by the selection below themselves
// and moves the selection onto the copy.
func (d *Document) DuplicateLine() error {
	first, last := d.selectedLines()
	start := d.lineStart(first)
	_, end := d.lineRange(last)
	block, err := d.buf.Slice(start, end)
	if err != nil {
		return fmt.Errorf("duplicate line: %w", err)
	}
	ins := string(d.eol.Bytes()) + string(block)
	shift := len(ins)
	after := Selection{d.sel.Anchor + shift, d.sel.Head + shift}
	return d.replace(end, end, ins, after, "")
}

// TrimTrailingSpace removes spaces and tabs at the end of the lines touched
// by the selection, or of all lines when nothing is selected, as one undo
// step. It returns the number of lines changed.
func (d *Document) TrimTrailingSpace() (int, error) {
	first, last := 0, d.LineCount()-1
	if !d.sel.Empty() {
		first, last = d.selectedLines()
	}
	d.hist.Seal()
	n := 0
	for line := last; line >= first; line-- {
		start, end := d.lineRange(line)
		text := d.Line(line)
		keep := len(strings.TrimRight(string(text), " \t"))
		if keep == len(text) {
			continue
		}
		after := d.sel.mapReplace(start+keep, end, 0)
		if err := d.replace(start+keep, end, "", after, keyTrim); err != nil {
			return n, fmt.Errorf("trim trailing space: %w", err)
		}
		n++
	}
	d.hist.Seal()
	return n, nil
}

// TrimLeadingSpace removes spaces and tabs at the start of the lines touched
// by the selection, or of all lines when nothing is selected, as one undo
// step. It returns the number of lines changed.
func (d *Document) TrimLeadingSpace() (int, error) {
	first, last := 0, d.LineCount()-1
	if !d.sel.Empty() {
		first, last = d.selectedLines()
	}
	n, err := d.setIndents(first, last, func(int) []byte { return nil })
	if err != nil {
		return n, fmt.Errorf("trim leading space: %w", err)
	}
	return n, nil
}

// AlignToPrevious gives the lines touched by the selection the leading
// whitespace of the nearest non-blank line above them. It returns the number
// of lines changed.
func (d *Document) AlignToPrevious() (int, error) {
	first, last := d.selectedLines()
	ref := first - 1
	for ref >= 0 && d.isBlank(ref) {
		ref--
	}
	if ref < 0 {
		return 0, errors.New("no previous line")
	}
	return d.alignTo(first, last, ref)
}

// AlignToNext gives the lines touched by the selection the leading
// whitespace of the nearest non-blank line below them. It returns the number
// of lines changed.
func (d *Document) AlignToNext() (int, error) {
	first, last := d.selectedLines()
	ref := last + 1
	for ref < d.LineCount() && d.isBlank(ref) {
		ref++
	}
	if ref >= d.LineCount() {
		return 0, errors.New("no next line")
	}
	return d.alignTo(first, last, ref)
}

func (d *Document) alignTo(first, last, ref int) (int, error) {
	text := d.Line(ref)
	indent := text[:leadingSpace(text)]
	n, err := d.setIndents(first, last, func(int) []byte { return indent })
	if err != nil {
		return n, fmt.Errorf("align: %w", err)
	}
	return n, nil
}

// setIndents replaces the leading whitespace of the non-blank lines first..last
// with indent(line) as one undo step, bottom-up so earlier offsets stay valid.
func (d *Document) setIndents(first, last int, indent func(line int) []byte) (int, error) {
	d.hist.Seal()
	n := 0
	for line := last; line >= first; line-- {
		if d.isBlank(line) {
			continue
		}
		start, _ := d.lineRange(line)
		text := d.Line(line)
		old := text[:leadingSpace(text)]
		want := indent(line)
		if bytes.Equal(old, want) {
			continue
		}
		after := d.sel.mapReplace(start, start+len(old), len(want))
		if err := d.replace(start, start+len(old), string(want), after, keyIndent); err != nil {
			return n, err
		}
		n++
	}
	d.hist.Seal()
	return n, nil
}

// isBlank reports whether the line holds only spaces and tabs.
func (d *Document) isBlank(line int) bool {
	text := d.Line(line)
	return leadingSpace(text) == len(text)
}

// leadingSpace is the length of the run of spaces and tabs at the start of text.
func leadingSpace(text []byte) int {
	return len(text) - len(bytes.TrimLeft(text, " \t"))
}

// SelectLine selects the cursor's line including its line break; repeated
// calls extend the selection by one line.
func (d *Document) SelectLine() {
	// A whole-line selection ends at the next line's start, so taking the
	// line after the end's line extends it by one.
	start, end := d.sel.Range()
	d.SetSelection(Selection{d.lineStart(d.lineOf(start)), d.lineStart(d.lineOf(end) + 1)})
}

// SelectAll selects the whole document.
func (d *Document) SelectAll() {
	d.SetSelection(Selection{0, d.buf.Len()})
}

// Undo reverts the last undo step. It reports false when there was nothing to undo.
func (d *Document) Undo() (bool, error) {
	state, ok, err := d.hist.Undo(recorder{d})
	if err != nil || !ok {
		return false, err
	}
	d.restore(state)
	return true, nil
}

// Redo re-applies the last undone step. It reports false when there was nothing to redo.
func (d *Document) Redo() (bool, error) {
	state, ok, err := d.hist.Redo(recorder{d})
	if err != nil || !ok {
		return false, err
	}
	d.restore(state)
	return true, nil
}

// replace swaps [start, end) for text, sets the selection to after, shifts
// the secondary cursors and records one history edit with the given
// coalescing key.
func (d *Document) replace(start, end int, text string, after Selection, key string) error {
	before := d.state()
	if d.op != nil && key == "" {
		// One forEachCursor run is one undo step.
		key = fmt.Sprintf("cursors#%d", d.opSeq)
	}
	// A change bigger than the undo budget is not copied: it is applied
	// and the history is dropped, since it could not be kept anyway.
	untracked := end-start > d.undoBudget || len(text) > d.undoBudget
	var removed []byte
	var err error
	if untracked {
		err = d.buf.Discard(start, end-start)
	} else {
		removed, err = d.buf.Delete(start, end-start)
	}
	if err != nil {
		return fmt.Errorf("edit: %w", err)
	}
	if err := d.buf.Insert(start, []byte(text)); err != nil {
		return fmt.Errorf("edit: %w", err)
	}
	d.logChange(start, end-start, len(text))
	// An edit can fuse clusters (e.g. "x" typed before a combining mark),
	// so move the selection past any cluster it now falls inside.
	after = Selection{d.snapForward(after.Anchor), d.snapForward(after.Head)}
	d.sel = after
	for i, s := range d.extra {
		s = s.mapReplace(start, end, len(text))
		if d.op == nil {
			s = Selection{d.snapForward(s.Anchor), d.snapForward(s.Head)}
		}
		d.extra[i] = s
	}
	if d.op == nil {
		d.mergeCursors()
	}
	d.goal = -1
	if untracked {
		d.hist.Clear()
		d.undoLost = true
		return nil
	}
	d.hist.Record(history.Edit{Off: start, Removed: removed, Inserted: []byte(text)}, before, d.state(), key)
	return nil
}

// mapReplace returns s adjusted for replacing [start, end) with n bytes:
// offsets after the range shift, offsets inside it move to its new end.
func (s Selection) mapReplace(start, end, n int) Selection {
	m := func(off int) int {
		switch {
		case off >= end:
			return off + n - (end - start)
		case off > start:
			return start + n
		default:
			return off
		}
	}
	return Selection{m(s.Anchor), m(s.Head)}
}

// selectedLines returns the first and last line touched by the selection. A
// selection ending at column 0 does not include that last line.
func (d *Document) selectedLines() (first, last int) {
	start, end := d.sel.Range()
	first, last = d.lineOf(start), d.lineOf(end)
	if end > start && last > first && end == d.lineStart(last) {
		last--
	}
	return first, last
}

func (d *Document) normalizeEOL(text string) string {
	text = buffer.ToLF(text)
	if eol := string(d.eol.Bytes()); eol != "\n" {
		text = strings.ReplaceAll(text, "\n", eol)
	}
	return text
}
