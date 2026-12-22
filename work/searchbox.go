package main

import (
	"runtime"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	mygostyle "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"

	"candle/lang"
)

// The search box is DelaTrader's own, not a TextInput: an input method's
// letters are a TextInput's only once chosen, so with Pinyin on, sndk found
// nothing until Enter, and with input methods turned off for it, 闪迪 could
// not be typed at all. This box sees the composition as it is typed
// and searches it with the rest: sndk, ywd and shandi as they
// are typed, 闪迪 once chosen. It edits as a field does: the caret and a
// selection, by the keys, the pointer and the clipboard.

// searchBox is the box's editing of a.query: the caret and the selection,
// in runes, and an input method's composition at the caret.
type searchBox struct {
	caret, anchor int    // a selection between them
	compose       string // not the query's until chosen
	composeCaret  int    // in the composition's runes
	seen          string // the query as the box last had it, to tell when the app set it
	focused       bool
	dragging      bool
	scroll        float32   // how far left the text has moved, keeping the caret in sight
	xs            []float32 // where each rune of the text shown begins, and its end
	results       *ui.Signal[searchFieldState]
	selected      *ui.Signal[string]
	undo, redo    []searchEdit // the query before each edit, and after each undo
	lastEdit      string       // the kind of the last edit, typing running into one step
	// seed is the letter whose key opened the symbol search, typed in it
	// at seeded: the key's own text, should it come after, is not typed
	// again.
	seed   string
	seeded time.Time

	queryRun, placeholderRun searchGlyphRun
}

// A searchEdit is the query as it was, for Undo.
type searchEdit struct {
	q             string
	caret, anchor int
}

// pickFont is the symbol search's field, large as TradingView's.
var pickFont = ui.Font{Size: 20}

// The keys that move by a word and to an end of the line: Option and
// Command on macOS, Ctrl and Home or End elsewhere.
var wordMod, lineMod = func() (ui.Modifiers, ui.Modifiers) {
	if runtime.GOOS == "darwin" {
		return ui.Alt, ui.Super
	}
	return ui.Ctrl, 0
}()

// The result list follows both the committed text and the active preedit.
type searchFieldState struct {
	query, compose string
}

func (a *application) fieldState() searchFieldState {
	return searchFieldState{a.query, a.qb.compose}
}

func (a *application) searchState() *ui.Signal[searchFieldState] {
	if a.qb.results == nil {
		a.qb.results = ui.NewSignal(a.fieldState())
	}
	return a.qb.results
}

func (a *application) publishSearch() {
	if a.qb.results != nil {
		a.qb.results.Set(a.fieldState())
	}
}

func (a *application) setSearchQuery(q string) {
	a.query = q
	a.qb.sync(q)
	a.qb.compose, a.qb.composeCaret = "", 0
	a.publishSearch()
}

// searchQuery includes the composition at the caret, with its syllables run together.
func (a *application) searchQuery() string {
	a.searchState().Get()
	b := &a.qb
	b.sync(a.query)
	if b.compose == "" {
		return strings.TrimSpace(a.query)
	}
	r := []rune(a.query)
	at := min(b.caret, len(r))
	comp := strings.Map(func(c rune) rune {
		if c == '\'' || c == '’' || unicode.IsSpace(c) {
			return -1
		}
		return c
	}, b.compose)
	return strings.TrimSpace(string(r[:at]) + comp + string(r[at:]))
}

// clearSearch empties the search, as picking a market or the box's ✕ does,
// the symbol search's filters kept.
func (a *application) clearSearch() {
	a.searchIdx, a.searchReveal = 0, false
	a.searchShown = searchFilter{}
	a.visibleSearchHits = a.visibleSearchHits[:0]
	a.setSearchQuery("")
}

// sync puts the caret at the end of a query the app set, which Undo does
// not take back.
func (b *searchBox) sync(q string) {
	if q != b.seen {
		n := utf8.RuneCountInString(q)
		b.caret, b.anchor, b.seen = n, n, q
		b.undo, b.redo, b.lastEdit = nil, nil, ""
	}
	n := utf8.RuneCountInString(q)
	b.caret, b.anchor = min(b.caret, n), min(b.anchor, n)
}

func (b *searchBox) sel() (lo, hi int) { return min(b.caret, b.anchor), max(b.caret, b.anchor) }

// replace puts s in place of the selection, the caret after it. A line
// break or a tab pasted is a space; other control characters are dropped.
func (b *searchBox) replace(q *string, s string) {
	s = strings.Map(func(c rune) rune {
		switch {
		case c == '\n' || c == '\r' || c == '\t':
			return ' '
		case unicode.IsControl(c):
			return -1
		}
		return c
	}, s)
	r := []rune(*q)
	lo, hi := b.sel()
	*q = string(r[:lo]) + s + string(r[hi:])
	b.caret = lo + utf8.RuneCountInString(s)
	b.anchor, b.seen = b.caret, *q
}

// edit replaces the selection with s, as replace does, remembering the
// query for Undo: typing, or deleting, one key after another is one step.
func (b *searchBox) edit(q *string, s, kind string) {
	lo, hi := b.sel()
	b.editAt(q, lo, hi, s, kind)
}

// editAt is edit of runes lo to hi, as Backspace deletes the rune before
// the caret: Undo puts back the caret and the selection as they were.
func (b *searchBox) editAt(q *string, lo, hi int, s, kind string) {
	if s == "" && lo == hi {
		return
	}
	if kind != b.lastEdit || kind != "type" && kind != "delete" {
		b.undo = append(b.undo, searchEdit{*q, b.caret, b.anchor})
		if len(b.undo) > 100 {
			b.undo = b.undo[1:]
		}
	}
	b.redo, b.lastEdit = nil, kind
	b.anchor, b.caret = lo, hi
	b.replace(q, s)
}

// undoEdit takes the last edit back, or with redo the last undone again.
func (b *searchBox) undoEdit(q *string, redo bool) {
	from, to := &b.undo, &b.redo
	if redo {
		from, to = to, from
	}
	if len(*from) == 0 {
		return
	}
	e := (*from)[len(*from)-1]
	*from = (*from)[:len(*from)-1]
	*to = append(*to, searchEdit{*q, b.caret, b.anchor})
	*q, b.caret, b.anchor, b.seen, b.lastEdit = e.q, e.caret, e.anchor, e.q, ""
}

// move puts the caret at i, the selection stretching from the anchor if
// extend.
func (b *searchBox) move(q string, i int, extend bool) {
	b.lastEdit = "" // typing after the caret moved is another step
	b.caret = max(0, min(i, utf8.RuneCountInString(q)))
	if !extend {
		b.anchor = b.caret
	}
}

// wordBefore and wordAfter are where the word before or after rune i
// begins or ends, past the spaces next to i.
func wordBefore(r []rune, i int) int {
	for i > 0 && unicode.IsSpace(r[i-1]) {
		i--
	}
	for i > 0 && !unicode.IsSpace(r[i-1]) {
		i--
	}
	return i
}

func wordAfter(r []rune, i int) int {
	for i < len(r) && unicode.IsSpace(r[i]) {
		i++
	}
	for i < len(r) && !unicode.IsSpace(r[i]) {
		i++
	}
	return i
}

// searchClient connects the single-line rune editor to the retained field.
type searchClient struct {
	*application
	el        ui.Element
	clipboard ui.Clipboard
	font      ui.Font
	metrics   ui.FontMetrics
}

func (c *searchClient) changed() {
	c.el.Repaint()
	c.publishSearch()
}

func (c *searchClient) editRange(replace bool, from, to int) (int, int) {
	b := &c.qb
	b.sync(c.query)
	if !replace {
		return b.sel()
	}
	n := utf8.RuneCountInString(c.query)
	return max(0, min(from, to, n)), max(0, min(max(from, to), n))
}

func (c *searchClient) InsertText(s string, replace bool, from, to int) {
	b := &c.qb
	lo, hi := c.editRange(replace, from, to)
	b.compose, b.composeCaret = "", 0
	seed := b.seed
	b.seed = ""
	if seed != "" && s == seed && c.query == seed && time.Since(b.seeded) < 100*time.Millisecond {
		c.changed()
		return
	}
	// Windows sends Enter, Tab and Backspace as characters after their keys.
	if strings.TrimFunc(s, unicode.IsControl) != "" || replace && s == "" {
		b.editAt(&c.query, lo, hi, s, "type")
	}
	c.changed()
}

func (c *searchClient) Compose(s string, caret int, replace bool, from, to int) {
	b := &c.qb
	lo, hi := c.editRange(replace, from, to)
	if replace || s != "" && b.compose == "" {
		b.editAt(&c.query, lo, hi, "", "type")
		b.caret, b.anchor = lo, lo
	}
	b.compose, b.composeCaret = s, max(0, min(caret, utf8.RuneCountInString(s)))
	c.changed()
}

func (c *searchClient) EndComposition() {
	c.qb.compose, c.qb.composeCaret = "", 0
	c.changed()
}

func (c *searchClient) pointer(ev ui.PointerEvent) {
	b := &c.qb
	b.sync(c.query)
	switch ev.Kind {
	case ui.PointerPress:
		if ev.Button != 0 {
			return
		}
		if b.compose == "" {
			if ev.Clicks >= 2 {
				b.anchor, b.caret = 0, utf8.RuneCountInString(c.query)
			} else {
				b.move(c.query, b.indexAt(ev.X), ev.Mods&ui.Shift != 0)
			}
		}
		b.dragging = true
	case ui.PointerMove:
		if b.dragging && ev.Button == 0 && b.compose == "" {
			b.move(c.query, b.indexAt(ev.X), true)
		}
	case ui.PointerRelease, ui.PointerCancel:
		b.dragging = false
	}
	c.el.Repaint()
}

// Command answers Edit menu validation and performs the enabled command.
func (a *searchClient) Command(cmd string, run bool) bool {
	b := &a.qb
	b.sync(a.query)
	lo, hi := b.sel()
	if !run {
		switch cmd {
		case "selectAll":
			return a.query != ""
		case "copy", "cut", "delete":
			return lo != hi
		case "paste", "pasteAndMatchStyle":
			return a.clipboard.Text() != ""
		case "undo":
			return len(b.undo) > 0
		case "redo":
			return len(b.redo) > 0
		}
		return false
	}
	switch cmd {
	case "selectAll":
		b.anchor, b.caret = 0, utf8.RuneCountInString(a.query)
	case "copy", "cut":
		if lo == hi {
			return true
		}
		a.clipboard.SetText(string([]rune(a.query)[lo:hi]))
		if cmd == "cut" {
			b.edit(&a.query, "", "cut")
		}
	case "paste", "pasteAndMatchStyle":
		if s := a.clipboard.Text(); s != "" {
			b.edit(&a.query, s, "paste")
		}
	case "delete":
		b.edit(&a.query, "", "cut")
	case "undo", "redo":
		b.undoEdit(&a.query, cmd == "redo")
	default:
		return false
	}
	a.changed()
	return true
}

func stepSearchIndex(idx *int, count int, key ui.Key) bool {
	if count == 0 {
		return false
	}
	switch key {
	case ui.KeyDown:
		*idx = (*idx + 1) % count
	case ui.KeyUp:
		*idx = (*idx + count - 1) % count
	default:
		return false
	}
	return true
}

func (a *application) firstFinding() string {
	q := a.searchQuery()
	for _, g := range a.searchGroups(a.filter(q)) {
		return g.hits[0].Symbol
	}
	return ""
}

// searchKey takes the keys that edit and move: those typing text come as
// text after them, and while an input method composes, the keys are its own.
func (a *searchClient) searchKey(ev ui.KeyEvent) bool {
	b := &a.qb
	b.sync(a.query)
	if b.compose != "" { // the platforms keep them from us; should one come, it is still not ours
		return true
	}
	r := []rune(a.query)
	lo, hi := b.sel()
	shift := ev.Mods&ui.Shift != 0
	word := wordMod != 0 && ev.Mods&wordMod != 0
	line := lineMod != 0 && ev.Mods&lineMod != 0
	cmd := ev.Mods&ui.Cmd != 0
	switch ev.Key {
	case ui.KeyDown, ui.KeyUp:
		f := a.filter(a.searchQuery())
		if ev.Mods == 0 && f == a.searchShown {
			a.searchReveal = stepSearchIndex(&a.searchIdx, len(a.visibleSearchHits), ev.Key)
			if a.searchReveal {
				a.qb.selected.Set(a.visibleSearchHits[a.searchIdx].Symbol)
			}
		}
	case ui.KeyEnter:
		f := a.filter(a.searchQuery())
		sym := ""
		if f == a.searchShown && a.searchIdx < len(a.visibleSearchHits) {
			sym = a.visibleSearchHits[a.searchIdx].Symbol
		} else {
			sym = a.firstFinding()
		}
		if sym != "" {
			a.choose(sym)
		}
	case ui.KeyEscape:
		if a.query == "" {
			return false
		}
		a.clearSearch()
	case ui.KeyBackspace, ui.KeyDelete:
		if lo == hi {
			back, at := ev.Key == ui.KeyBackspace, b.caret
			switch {
			case back && line:
				lo = 0
			case back && word:
				lo = wordBefore(r, at)
			case back:
				lo = max(0, at-1)
			case line:
				hi = len(r)
			case word:
				hi = wordAfter(r, at)
			default:
				hi = min(len(r), at+1)
			}
		}
		b.editAt(&a.query, lo, hi, "", "delete")
	case ui.KeyLeft:
		switch {
		case line:
			b.move(a.query, 0, shift)
		case word:
			b.move(a.query, wordBefore(r, b.caret), shift)
		case lo < hi && !shift:
			b.move(a.query, lo, false)
		default:
			b.move(a.query, b.caret-1, shift)
		}
	case ui.KeyRight:
		switch {
		case line:
			b.move(a.query, len(r), shift)
		case word:
			b.move(a.query, wordAfter(r, b.caret), shift)
		case lo < hi && !shift:
			b.move(a.query, hi, false)
		default:
			b.move(a.query, b.caret+1, shift)
		}
	case ui.KeyHome:
		b.move(a.query, 0, shift)
	case ui.KeyEnd:
		b.move(a.query, len(r), shift)
	case ui.KeyA, ui.KeyC, ui.KeyX, ui.KeyV, ui.KeyZ, ui.KeyY: // with no Edit menu taking them
		if !cmd || ev.Mods&ui.Alt != 0 {
			return false
		}
		name := map[ui.Key]string{ui.KeyA: "selectAll", ui.KeyC: "copy", ui.KeyX: "cut", ui.KeyV: "paste", ui.KeyZ: "undo", ui.KeyY: "redo"}[ev.Key]
		if ev.Key == ui.KeyZ && shift {
			name = "redo"
		}
		return a.Command(name, true)
	default:
		return false
	}
	a.changed()
	return true
}

// shown is the text the box shows, the composition at the caret, and where
// in it the caret and the selection are.
func (b *searchBox) shown(q string) (text string, caret, lo, hi int) {
	lo, hi = b.sel()
	if b.compose == "" {
		return q, min(b.caret, utf8.RuneCountInString(q)), lo, hi
	}
	r := []rune(q)
	at := min(b.caret, len(r))
	n := utf8.RuneCountInString(b.compose)
	return string(r[:at]) + b.compose + string(r[at:]), at + min(b.composeCaret, n), at, at
}

type searchGlyphRun struct {
	text   string
	font   ui.Font
	glyphs []ui.Glyph
}

func (r *searchGlyphRun) shape(text string, font ui.Font) []ui.Glyph {
	if r.text != text || r.font != font {
		r.text, r.font, r.glyphs = text, font, ui.Shape(text, font)
	}
	return r.glyphs
}

// lay finds where each rune of text begins, and its end, in font.
func (b *searchBox) lay(text string, font ui.Font) []ui.Glyph {
	if b.xs != nil && b.queryRun.text == text && b.queryRun.font == font {
		return b.queryRun.glyphs
	}
	g := b.queryRun.shape(text, font)
	n := utf8.RuneCountInString(text)
	xs := make([]float32, n+1)
	set := make([]bool, n+1)
	end := float32(0)
	for _, gl := range g {
		if c := gl.Cluster; c >= 0 && c <= n && !set[c] {
			xs[c], set[c] = gl.X, true
			// The runes of a cluster, as a ligature's, share its width.
			for k := 1; k < gl.Runes && c+k < n; k++ {
				xs[c+k], set[c+k] = gl.X+gl.Advance*float32(k)/float32(gl.Runes), true
			}
		}
		end = max(end, gl.X+gl.Advance)
	}
	xs[n], set[n] = end, true
	for i := n - 1; i >= 0; i-- { // a rune drawn with the one before: where the next begins
		if !set[i] {
			xs[i] = xs[i+1]
		}
	}
	b.xs = xs
	return g
}

// indexAt is the rune of the query nearest x, from the box's left.
func (b *searchBox) indexAt(x float32) int {
	x += b.scroll
	best := 0
	for i, at := range b.xs {
		if d, bd := abs32(at-x), abs32(b.xs[best]-x); d < bd {
			best = i
		}
	}
	return best
}

// layout shares the drawn caret and horizontal scroll with the input method.
func (c *searchClient) layout(r ui.Rect) (caretBox ui.Rect, lo, hi int) {
	b := &c.qb
	b.sync(c.query)
	text, caret, lo, hi := b.shown(c.query)
	b.lay(text, c.font)
	cx := b.xs[caret]
	if r.W > 0 {
		end := b.xs[len(b.xs)-1]
		b.scroll = max(0, min(b.scroll, end-r.W+2))
		b.scroll = min(cx, max(b.scroll, cx-r.W+2))
	}
	lineH := c.metrics.Ascent + c.metrics.Descent
	return ui.Rect{X: r.X + cx - b.scroll, Y: r.Y + (r.H-lineH)/2, W: 1, H: lineH}, lo, hi
}

func (c *searchClient) TextInputState() ui.TextInputState {
	caret, _, _ := c.layout(c.el.Bounds())
	lo, hi := c.qb.sel()
	return ui.TextInputState{Caret: caret, Text: c.query, Start: lo, End: hi}
}

func (a *application) searchField(t *ui.Theme, k palette, font ui.Font) ui.Element {
	b := &a.qb
	b.sync(a.query)
	el := ui.Box().Key("query").Style(mygostyle.Grow(1), mygostyle.MinWidth(0), mygostyle.Height(mygostyle.Fill), mygostyle.Cursor(mygostyle.CursorText)).FocusRing(false).
		Role(ui.RoleTextField).Label(lang.T("搜索交易对、期货、美股"))
	client := &searchClient{application: a, el: el, clipboard: ui.Current().Clipboard(), font: font, metrics: font.Metrics()}
	el.TextClient(client).OnKey(client.searchKey).OnPointer(client.pointer).OnFocus(func(focused bool) {
		b.focused = focused
		if !focused {
			b.dragging = false
		}
		el.Repaint()
	})
	ui.OnCleanup(func() {
		b.focused, b.dragging = false, false
		if b.compose != "" {
			client.EndComposition()
		}
	})
	state := a.searchState()
	ui.Watch(state.Get, func(_, _ searchFieldState) {
		el.Value(a.query)
		el.Repaint()
	})
	place := b.placeholderRun.shape(lang.T("代码、拼音或中文：PEPE、NQ、英伟达"), font)
	el.Draw(func(p *ui.Painter, r ui.Rect) {
		caret, lo, hi := client.layout(r)
		base := caret.Y + client.metrics.Ascent
		p.Clip(r, 0, func() {
			x0 := r.X - b.scroll
			if b.queryRun.text == "" {
				p.Glyphs(place, r.X, base, t.TextMuted)
			}
			if b.focused && lo < hi {
				p.Fill(ui.Rect{X: x0 + b.xs[lo], Y: caret.Y, W: b.xs[hi] - b.xs[lo], H: caret.H}, k.accent.Alpha(0.3), 0)
			}
			p.Glyphs(b.queryRun.glyphs, x0, base, t.Text)
			if n := utf8.RuneCountInString(b.compose); n > 0 {
				p.Fill(ui.Rect{X: x0 + b.xs[lo], Y: base + 2, W: b.xs[lo+n] - b.xs[lo], H: 1}, t.Text, 0)
			}
			if b.focused {
				p.Fill(caret, t.Text, 0)
			}
		})
	})
	return el
}
