package vxui

import (
	"regexp"
	"strconv"
	"strings"

	"github.com/memcode-ai/memcode/internal/theme"
)

// This is the useful subset of the old TUI's stream "absorb": markdown rendering, LaTeX math
// typesetting, the blank line above ⏺ tool blocks, code-fence gutters, |…| tables, prose indent,
// and reset-termination.
// Thinking-strip is intentionally omitted (the gateway strips thinking). Noise-rollup (the old
// TUI's trick of animating quiet research markers into the spinner instead of scrollback) is
// ALSO omitted here: quiet (●, shown=false) research lines like Read/List DO arrive from
// toolLineStat (agent/runtime) as single dim lines, and styleScrollbackLine mutes the label
// after the bullet — visible but visually subordinate to loud (⏺) activity. Truly internal
// tools (CodeQuery/RepoMap) emit no marker at all.

const sgrReset = "\x1b[0m"

var (
	mdHeader    = regexp.MustCompile(`^\s{0,3}#{1,6}\s+(.+?)\s*#*\s*$`)
	mdRule      = regexp.MustCompile(`^\s*(-{3,}|\*{3,}|_{3,})\s*$`)
	mdBullet    = regexp.MustCompile(`^(\s*)[-*+]\s+(.*)$`)
	mdBold      = regexp.MustCompile(`\*\*([^*]+?)\*\*`)
	mdItalic    = regexp.MustCompile(`\*([^*\s][^*]*?)\*`)
	mdUnderline = regexp.MustCompile(`(?i)<(?:u|ins)>([^<]+?)</(?:u|ins)>`)
	mdStrike    = regexp.MustCompile(`~~([^~]+?)~~`)
	ansiRe      = regexp.MustCompile("\x1b\\[[0-9;]*m")
	phRe        = regexp.MustCompile("\x00([0-9]+)\x00")
)

func stripSGR(s string) string {
	if !strings.ContainsRune(s, 0x1b) {
		return s
	}
	return ansiRe.ReplaceAllString(s, "")
}

// parseCodeFenceOpen checks whether line opens a CommonMark fenced code block
// (3+ backticks or tildes indented by at most 3 spaces).
func parseCodeFenceOpen(line string) (byte, int, bool) {
	plain := stripSGR(line)
	spaces := 0
	for spaces < len(plain) && plain[spaces] == ' ' {
		spaces++
	}
	if spaces > 3 || spaces >= len(plain) {
		return 0, 0, false
	}
	ch := plain[spaces]
	if ch != '`' && ch != '~' {
		return 0, 0, false
	}
	run := 0
	for spaces+run < len(plain) && plain[spaces+run] == ch {
		run++
	}
	if run < 3 {
		return 0, 0, false
	}
	info := plain[spaces+run:]
	if ch == '`' && strings.IndexByte(info, '`') >= 0 {
		return 0, 0, false
	}
	return ch, run, true
}

func isCodeFenceClose(line string, fenceChar byte, fenceLen int) bool {
	if fenceChar == 0 {
		fenceChar = '`'
	}
	if fenceLen < 3 {
		fenceLen = 3
	}
	plain := stripSGR(line)
	spaces := 0
	for spaces < len(plain) && plain[spaces] == ' ' {
		spaces++
	}
	if spaces > 3 || spaces >= len(plain) {
		return false
	}
	run := 0
	for spaces+run < len(plain) && plain[spaces+run] == fenceChar {
		run++
	}
	if run < fenceLen {
		return false
	}
	return strings.Trim(plain[spaces+run:], " \t") == ""
}

// isToolMarker reports whether a line begins a tool-activity block — either glyph the engine
// uses to head one (⏺ for memcode/colored tools, ● for the rest). A ⎿ result sub-line is part
// of the block above it, NOT a new block, so it deliberately isn't a marker.
func isToolMarker(line string) bool {
	t := strings.TrimSpace(stripSGR(line))
	return strings.HasPrefix(t, "⏺") || strings.HasPrefix(t, "●")
}

// isToolCont reports whether a line is a tool-block continuation (a ⎿ result sub-line). It
// belongs to the block above it, so it hugs the marker — no blank between them.
func isToolCont(line string) bool {
	return strings.HasPrefix(strings.TrimSpace(stripSGR(line)), "⎿")
}

// isToolBlockLine reports whether a line is part of a tool block (its marker or a ⎿ result).
func isToolBlockLine(line string) bool { return isToolMarker(line) || isToolCont(line) }

// toolContIndent is the alignment prefix toolResult uses for a ⎿ result's CONTINUATION lines:
// the corner glyph sits on the first line only, continuations align beneath it with no glyph.
// The stream renderer recognizes this so a multi-line result HUGS its ⎿ line instead of a blank
// being wrongly injected before each glyph-less continuation. Keep in sync with toolResult.
const toolContIndent = "     "

// isToolContinuation reports whether a line is a ⎿-result continuation — a glyph-less line
// carrying toolResult's alignment indent. Callers gate this on "the previous line was part of
// the tool block" so ordinary prose is never mistaken for a continuation.
func isToolContinuation(line string) bool {
	return strings.HasPrefix(stripSGR(line), toolContIndent)
}

// startsWithToolGlyph reports whether a streamed chunk begins a discrete tool line (⏺ or ⎿),
// so it can be forced onto its own row instead of gluing onto unterminated prose.
func startsWithToolGlyph(chunk string) bool {
	t := strings.TrimLeft(stripSGR(chunk), " \t")
	return strings.HasPrefix(t, "⏺") || strings.HasPrefix(t, "⎿")
}

func renderCodeLine(line string) string {
	p := theme.Active().Palette
	return ansiSGR(p.Dim, false) + "▏ " + sgrReset + ansiSGR(p.Muted, false) + line + sgrReset
}

// mdToANSI renders one line of light markdown (including LaTeX math) to ANSI.
// Pre-styled lines (diffs) pass through.
func mdToANSI(line string) string {
	return strings.Join(mdToANSILines(line, 0), "\n")
}

func mdToANSILines(line string, width int) []string {
	if strings.ContainsRune(line, 0x1b) {
		return []string{line}
	}
	p := theme.Active().Palette
	if mdRule.MatchString(line) {
		return []string{ansiSGR(p.Dim, false) + strings.Repeat("─", 24) + sgrReset}
	}
	if strings.HasPrefix(strings.TrimSpace(line), "|") {
		cells := tableCells(line)
		if isTableSeparator(cells) {
			return nil
		}
		rendered := make([]string, len(cells))
		for i, c := range cells {
			rendered[i] = strings.ReplaceAll(mdInlineWithWidth(c, width), "\n", "; ")
		}
		return []string{strings.Join(rendered, "   ")}
	}
	if m := mdHeader.FindStringSubmatch(line); m != nil {
		hdr := ansiSGR(p.Brand, true)
		sub := renderInlineLines(m[1], hdr, width)
		for i, ln := range sub {
			sub[i] = hdr + ln + sgrReset
		}
		return sub
	}
	if m := mdBullet.FindStringSubmatch(line); m != nil {
		sub := renderInlineLines(m[2], "", width)
		if len(sub) == 0 {
			return []string{m[1] + "• "}
		}
		out := make([]string, len(sub))
		out[0] = m[1] + "• " + sub[0]
		for i := 1; i < len(sub); i++ {
			out[i] = m[1] + "  " + sub[i]
		}
		return out
	}
	return renderInlineLines(line, "", width)
}

func mdInlineWithWidth(s string, width int) string {
	return strings.Join(renderInlineLines(s, "", width), "\n")
}

type placeholderSpan struct {
	text  string
	block bool
}

func renderInlineLines(s, outerSGR string, width int) []string {
	if strings.IndexByte(s, 0) >= 0 {
		s = strings.ReplaceAll(s, "\x00", "")
	}
	segs := scanInlineSegments(s)
	if len(segs) == 0 {
		return []string{""}
	}
	if len(segs) == 1 && segs[0].kind == segText {
		return []string{applyEmphasis(segs[0].text, outerSGR)}
	}

	p := theme.Active().Palette
	var prose strings.Builder
	var spans []placeholderSpan
	hasBlock := false

	addPlaceholder := func(text string, block bool) {
		idx := len(spans)
		spans = append(spans, placeholderSpan{text: text, block: block})
		if block {
			hasBlock = true
		}
		prose.WriteByte(0)
		prose.WriteString(strconv.Itoa(idx))
		prose.WriteByte(0)
	}

	for _, seg := range segs {
		switch seg.kind {
		case segText:
			prose.WriteString(seg.text)
		case segCode:
			styled := ansiSGR(p.Secondary, false) + seg.text + sgrReset + outerSGR
			addPlaceholder(styled, false)
		case segInlineMath:
			if r, ok := renderMath(seg.text, true, width); ok {
				addPlaceholder(r, strings.IndexByte(r, '\n') >= 0)
			} else {
				prose.WriteString(seg.text)
			}
		case segDisplayMath:
			if r, ok := renderMath(seg.text, false, width); ok {
				addPlaceholder(r, true)
			} else {
				prose.WriteString(seg.text)
			}
		}
	}

	styled := applyEmphasis(prose.String(), outerSGR)
	if !hasBlock {
		expanded := phRe.ReplaceAllStringFunc(styled, func(m string) string {
			idx, _ := strconv.Atoi(m[1 : len(m)-1])
			if idx >= 0 && idx < len(spans) {
				return spans[idx].text
			}
			return ""
		})
		return []string{expanded}
	}

	// At least one display/multi-row math span is present: place surrounding inline
	// prose on its own lines and indent 2D math rows cleanly underneath.
	var lines []string
	var cur strings.Builder
	flushCur := func() {
		if t := strings.TrimSpace(stripSGR(cur.String())); t != "" {
			lines = append(lines, strings.Trim(cur.String(), " \t"))
		}
		cur.Reset()
	}

	locs := phRe.FindAllStringSubmatchIndex(styled, -1)
	pos := 0
	for _, m := range locs {
		cur.WriteString(styled[pos:m[0]])
		idx, _ := strconv.Atoi(styled[m[2]:m[3]])
		if idx >= 0 && idx < len(spans) {
			sp := spans[idx]
			if sp.block {
				flushCur()
				for _, row := range strings.Split(sp.text, "\n") {
					lines = append(lines, "  "+row)
				}
			} else {
				cur.WriteString(sp.text)
			}
		}
		pos = m[1]
	}
	cur.WriteString(styled[pos:])
	flushCur()
	if len(lines) == 0 {
		return []string{""}
	}
	return lines
}

func applyEmphasis(s, outerSGR string) string {
	s = mdBold.ReplaceAllStringFunc(s, func(m string) string {
		return "\x1b[1m" + strings.Trim(m, "*") + "\x1b[22m" + outerSGR
	})
	s = mdItalic.ReplaceAllStringFunc(s, func(m string) string {
		return "\x1b[3m" + strings.Trim(m, "*") + "\x1b[23m" + outerSGR
	})
	s = mdUnderline.ReplaceAllStringFunc(s, func(m string) string {
		sub := mdUnderline.FindStringSubmatch(m)
		return "\x1b[4m" + sub[1] + "\x1b[24m" + outerSGR
	})
	s = mdStrike.ReplaceAllStringFunc(s, func(m string) string {
		return "\x1b[9m" + strings.Trim(m, "~") + "\x1b[29m" + outerSGR
	})
	return s
}

// tableCells splits a |...| Markdown table row into cells while ignoring `|`
// inside inline code spans, inline/display math delimiters, and escaped `\|`.
func tableCells(line string) []string {
	s := strings.TrimSpace(line)
	var cells []string
	var cur strings.Builder
	flush := func() {
		if c := strings.TrimSpace(cur.String()); c != "" {
			cells = append(cells, c)
		}
		cur.Reset()
	}

	n := len(s)
	i := 0
	for i < n {
		c := s[i]
		if c == '\\' && i+1 < n && !isEscapedAt(s, i) {
			if s[i+1] == '|' {
				cur.WriteByte('|')
				i += 2
				continue
			}
			if s[i+1] == '(' {
				if end := findBackslashCloser(s, i+2, ')'); end >= 0 {
					cur.WriteString(s[i : end+2])
					i = end + 2
					continue
				}
			}
			if s[i+1] == '[' {
				if end := findBackslashCloser(s, i+2, ']'); end >= 0 {
					cur.WriteString(s[i : end+2])
					i = end + 2
					continue
				}
			}
			cur.WriteString(s[i : i+2])
			i += 2
			continue
		}
		if c == '`' && !isEscapedAt(s, i) {
			run := 0
			for i+run < n && s[i+run] == '`' {
				run++
			}
			if closeIdx := findBacktickClose(s, i+run, run); closeIdx >= 0 {
				cur.WriteString(s[i : closeIdx+run])
				i = closeIdx + run
				continue
			}
			cur.WriteString(s[i : i+run])
			i += run
			continue
		}
		if c == '$' && !isEscapedAt(s, i) {
			if i+1 < n && s[i+1] == '$' {
				if end := findDoubleDollarCloser(s, i+2); end >= 0 {
					cur.WriteString(s[i : end+2])
					i = end + 2
					continue
				}
			} else if i+1 < n && !isMathSpace(s[i+1]) {
				if end := findInlineDollarClose(s, i); end >= 0 {
					cur.WriteString(s[i : end+1])
					i = end + 1
					continue
				}
			}
		}
		if c == '|' {
			flush()
			i++
			continue
		}
		cur.WriteByte(c)
		i++
	}
	flush()
	return cells
}

func isTableSeparator(cells []string) bool {
	if len(cells) == 0 {
		return false
	}
	for _, c := range cells {
		if strings.Trim(c, ":- ") != "" {
			return false
		}
	}
	return true
}

// styleScrollbackLine styles a kept line: muted ● markers stay flush-left; pre-styled lines
// (⏺ tool markers, diffs) pass through; prose is indented two spaces and markdown-rendered.
func styleScrollbackLine(line string) string {
	return strings.Join(styleScrollbackLines(line, 0), "\n")
}

func styleScrollbackLines(line string, width int) []string {
	if strings.HasPrefix(strings.TrimSpace(stripSGR(line)), "●") {
		// Quiet research line. The runtime colors the leading ● bullet on-theme (same accent as
		// the loud ⏺ marker); keep that colored bullet and mute only the label after it, so the
		// quiet/loud hierarchy stays without forcing the bullet gray. A plain ● with no SGR
		// (older path / tests) falls back to muting the whole line.
		if i := strings.Index(line, sgrReset); i >= 0 {
			head, tail := line[:i+len(sgrReset)], line[i+len(sgrReset):]
			return []string{head + ansiSGR(theme.Active().Palette.Muted, false) + tail + sgrReset}
		}
		return []string{ansiSGR(theme.Active().Palette.Muted, false) + line + sgrReset}
	}
	if strings.ContainsRune(line, 0x1b) {
		return []string{line}
	}
	rendered := mdToANSILines(line, width)
	if len(rendered) == 0 {
		return nil
	}
	out := make([]string, len(rendered))
	for i, r := range rendered {
		out[i] = "  " + r
	}
	return out
}

// absorbOutput turns a streamed engine chunk into finished scrollback lines (or "" if the line
// isn't complete yet). It owns the cross-chunk buffers via appState (appendBuf, inCodeFence,
// inMathBlock, lastBlank). The returned text has no trailing newline; callers add one.
func (s *appState) absorbOutput(chunk string) string {
	if startsWithToolGlyph(chunk) {
		if b := s.appendBuf.String(); b != "" && !strings.HasSuffix(b, "\n") {
			s.appendBuf.WriteString("\n") // de-merge: tool line starts its own row
		}
	}
	s.appendBuf.WriteString(chunk)
	full := s.appendBuf.String()
	nl := strings.LastIndexByte(full, '\n')
	if nl < 0 {
		return ""
	}
	lines := strings.Split(full[:nl], "\n")
	s.appendBuf.Reset()
	s.appendBuf.WriteString(full[nl+1:])

	// A tool block (a ⏺/● marker plus its ⎿ result lines) is isolated by ONE blank line on each
	// side — above when entering it (prose/another block → marker) and below when leaving it
	// (block → prose). Within the block, marker and ⎿ lines hug. prevBlock/prevBlank track the
	// previous emitted CONTENT line across the chunk boundary (seeded from s.lastTool/lastBlank).
	var keep []string
	prevBlock, prevBlank := s.lastTool, s.lastBlank
	for _, ln := range lines {
		if s.inCodeFence {
			if isCodeFenceClose(ln, s.codeFenceChar, s.codeFenceLen) {
				s.inCodeFence = false
				s.codeFenceChar = 0
				s.codeFenceLen = 0
				continue
			}
			keep = append(keep, renderCodeLine(ln))
			prevBlock, prevBlank = false, false
			continue
		}
		if ch, run, ok := parseCodeFenceOpen(ln); ok {
			if s.inMathBlock {
				s.flushIncompleteMath(&keep)
				prevBlock, prevBlank = false, false
			}
			s.inCodeFence = true
			s.codeFenceChar = ch
			s.codeFenceLen = run
			continue // drop the fence marker
		}
		if s.inMathBlock {
			if isToolMarker(ln) {
				s.flushIncompleteMath(&keep)
				prevBlock, prevBlank = false, false
				// Fall through to handle the tool marker line below.
			} else if strings.TrimSpace(stripSGR(ln)) == "" &&
				(s.mathDelim == `\)` || (!s.mathStandalone && !strings.ContainsAny(s.mathBuf.String(), `\^_={}`))) {
				s.flushIncompleteMath(&keep)
				keep = append(keep, ln)
				prevBlock, prevBlank = false, true
				continue
			} else {
				if closeIdx := findMultilineMathClose(ln, s.mathDelim); closeIdx >= 0 {
					s.mathBuf.WriteString(ln[:closeIdx])
					after := ln[closeIdx+len(s.mathDelim):]
					if prevBlock && len(keep) > 0 {
						keep = append(keep, "")
					}
					s.emitCompletedMath(&keep, after)
					prevBlock, prevBlank = false, false
				} else {
					s.mathBuf.WriteString(ln)
					s.mathBuf.WriteByte('\n')
				}
				continue
			}
		}
		if strings.TrimSpace(stripSGR(ln)) == "" {
			keep = append(keep, ln) // preserve blanks for spacing
			prevBlock, prevBlank = false, true
			continue
		}
		// A ⎿ result's continuation lines carry only the alignment indent (no ⎿ glyph); treat them
		// as part of the block above so the result hugs its ⎿ line instead of a blank being injected
		// before the first continuation (the bug: glyph-less continuations read as "leaving" the block).
		block := isToolBlockLine(ln) || (prevBlock && isToolContinuation(ln))
		if !block && !strings.ContainsRune(ln, 0x1b) {
			if open, ok := findMultilineMathOpen(ln); ok {
				s.inMathBlock = true
				s.mathDelim = open.delim
				s.mathPrefix = open.prefix
				s.mathStandalone = open.standalone
				s.mathBuf.Reset()
				if open.initial != "" {
					s.mathBuf.WriteString(open.initial)
					s.mathBuf.WriteByte('\n')
				}
				continue
			}
		}
		enter := isToolMarker(ln) && !prevBlank // crossing INTO a tool block
		leave := !block && prevBlock            // crossing OUT of one into prose
		if (enter || leave) && len(keep) > 0 {
			keep = append(keep, "") // within-chunk separator; the boundary case is handled below
		}
		keep = append(keep, styleScrollbackLines(ln, s.width)...)
		prevBlock, prevBlank = block, false
	}
	for i, ln := range keep {
		if strings.ContainsRune(ln, 0x1b) && !strings.HasSuffix(ln, sgrReset) {
			keep[i] = ln + sgrReset // reset-terminate so color can't bleed into the next row
		}
	}
	hadLeadingBlank := len(keep) > 0 && strings.TrimSpace(stripSGR(keep[0])) == ""
	out := strings.TrimLeft(strings.Join(keep, "\n"), "\n")
	if strings.TrimSpace(stripSGR(out)) == "" {
		if len(keep) > 0 && !s.lastBlank {
			s.pendingBlank = true
			s.lastBlank = true
			s.lastTool = false
		}
		return ""
	}
	// Chunk boundary: separate this chunk's first content line from the previous scrollback when
	// it crosses a tool-block edge (entering a block, or leaving the previous chunk's block), or
	// when a paragraph-separating blank line arrived at a chunk boundary.
	first := out
	if j := strings.IndexByte(out, '\n'); j >= 0 {
		first = out[:j]
	}
	// A continuation as the chunk's FIRST line (the prev chunk ended inside the block) hugs too.
	firstBlock := isToolBlockLine(first) || (s.lastTool && isToolContinuation(first))
	enterFirst := isToolMarker(first) && !s.lastBlank
	leaveFirst := !firstBlock && s.lastTool && !s.lastBlank
	needBlank := enterFirst || leaveFirst || s.pendingBlank || (hadLeadingBlank && !s.lastBlank)
	s.pendingBlank = false
	if needBlank {
		out = "\n" + out
	}
	s.lastBlank = strings.HasSuffix(out, "\n")
	s.lastTool = prevBlock // block-ness of the last content line (⎿ continuations included), carried across chunks
	return out
}

func (s *appState) resetMathState() {
	s.inMathBlock = false
	s.mathDelim = ""
	s.mathPrefix = ""
	s.mathStandalone = false
	s.mathBuf.Reset()
}

func (s *appState) emitCompletedMath(keep *[]string, after string) {
	expr := s.mathBuf.String()
	delim := s.mathDelim
	prefix := s.mathPrefix
	s.resetMathState()

	if delim == `\)` {
		rendered, ok := renderMath(expr, true, s.width)
		if !ok {
			rendered = `\(` + expr + `\)`
		}
		combined := prefix + strings.ReplaceAll(rendered, "\n", " ") + after
		*keep = append(*keep, styleScrollbackLines(combined, s.width)...)
		return
	}

	if strings.TrimSpace(prefix) != "" {
		if m := mdBullet.FindStringSubmatch(prefix + "x"); m != nil && strings.TrimSpace(m[2]) == "x" {
			// Bullet item opening directly into display math (`- $$\n...\n$$`).
			if rendered, ok := renderMath(expr, false, s.width); ok {
				rows := strings.Split(rendered, "\n")
				for i, row := range rows {
					if i == 0 {
						*keep = append(*keep, "  "+m[1]+"• "+row)
					} else {
						*keep = append(*keep, "  "+m[1]+"  "+row)
					}
				}
				if strings.TrimSpace(after) != "" {
					*keep = append(*keep, styleScrollbackLines(strings.TrimLeft(after, " \t"), s.width)...)
				}
				return
			}
		} else {
			*keep = append(*keep, styleScrollbackLines(strings.TrimRight(prefix, " \t"), s.width)...)
		}
	}

	if rendered, ok := renderMath(expr, false, s.width); ok {
		for _, row := range strings.Split(rendered, "\n") {
			*keep = append(*keep, "    "+row)
		}
	}
	if strings.TrimSpace(after) != "" {
		*keep = append(*keep, styleScrollbackLines(strings.TrimLeft(after, " \t"), s.width)...)
	}
}

func (s *appState) flushIncompleteMath(keep *[]string) {
	expr := s.mathBuf.String()
	delim := s.mathDelim
	prefix := s.mathPrefix
	standalone := s.mathStandalone
	s.resetMathState()

	openTok := "$$"
	switch delim {
	case `\]`:
		openTok = `\[`
	case `\)`:
		openTok = `\(`
	}

	hasMath := delim != "$$" || standalone || strings.ContainsAny(expr, `\^_={}+-*/`)
	if hasMath && strings.TrimSpace(expr) != "" {
		if strings.TrimSpace(prefix) != "" && !isBlankOrMarkerPrefix(prefix) {
			*keep = append(*keep, styleScrollbackLines(strings.TrimRight(prefix, " \t"), s.width)...)
		}
		if rendered, ok := renderMath(expr, delim == `\)`, s.width); ok {
			if delim == `\)` {
				*keep = append(*keep, styleScrollbackLines(prefix+rendered, s.width)...)
			} else {
				for _, row := range strings.Split(rendered, "\n") {
					*keep = append(*keep, "    "+row)
				}
			}
			return
		}
	}

	raw := strings.TrimRight(prefix+openTok+expr, "\n")
	for _, ln := range strings.Split(raw, "\n") {
		*keep = append(*keep, styleScrollbackLines(ln, s.width)...)
	}
}

// flushOutput drains any partial trailing line or unclosed math/code block at a
// turn or block boundary.
func (s *appState) flushOutput() string {
	var parts []string
	if s.appendBuf.Len() > 0 {
		if out := s.absorbOutput("\n"); out != "" {
			parts = append(parts, out)
		}
	}
	if s.inMathBlock {
		var keep []string
		s.flushIncompleteMath(&keep)
		for i, ln := range keep {
			if strings.ContainsRune(ln, 0x1b) && !strings.HasSuffix(ln, sgrReset) {
				keep[i] = ln + sgrReset
			}
		}
		if out := strings.TrimLeft(strings.Join(keep, "\n"), "\n"); strings.TrimSpace(stripSGR(out)) != "" {
			parts = append(parts, out)
			s.lastBlank = false
			s.lastTool = false
		}
	}
	s.inCodeFence = false
	s.codeFenceChar = 0
	s.codeFenceLen = 0
	s.pendingBlank = false
	return strings.Join(parts, "\n")
}

// renderMarkdownBlock renders a complete multi-line Markdown block (including
// fenced code and display math) through the shared stream pipeline.
func renderMarkdownBlock(text string, width int) string {
	if strings.TrimSpace(text) == "" {
		return ""
	}
	st := appState{width: width, lastBlank: true}
	var parts []string
	if out := st.absorbOutput(strings.TrimRight(text, "\n") + "\n"); out != "" {
		parts = append(parts, out)
	}
	if rem := st.flushOutput(); rem != "" {
		parts = append(parts, rem)
	}
	return strings.Join(parts, "\n")
}
