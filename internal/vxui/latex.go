package vxui

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/doug/termtex"
	"github.com/mattn/go-runewidth"

	"github.com/memcode-ai/memcode/internal/theme"
)

const defaultDisplayMathWidth = 74

// displayMathWidth computes the target column budget for display equations from
// the current terminal width, leaving room for scrollback indentation and margin.
func displayMathWidth(termWidth int) int {
	if termWidth <= 0 {
		return defaultDisplayMathWidth
	}
	w := termWidth - 6
	if w < 32 {
		return 32
	}
	return w
}

// visualWidth measures the rendered terminal column width of s, ignoring ANSI SGR
// escapes and accounting for zero-width combining marks and wide Unicode glyphs.
func visualWidth(s string) int {
	return runewidth.StringWidth(stripSGR(s))
}

// commandAliases normalizes common LaTeX commands not yet in termtex's built-in
// tables to equivalents termtex typesets natively.
var commandAliases = []struct {
	cmd  string
	repl string
}{
	{"nexists", `\not\exists`},
	{"llbracket", "⟦"},
	{"rrbracket", "⟧"},
	{"defeq", `\coloneqq`},
	{"cfrac", `\dfrac`},
	{"dbinom", `\binom`},
	{"tbinom", `\binom`},
	{"xspace", ""},
	{"relax", ""},
}

var (
	reEnvEquation    = regexp.MustCompile(`\\(?:begin|end)\{(?:equation\*?|displaymath|math)\}`)
	reEnvSmallMatrix = regexp.MustCompile(`\\(begin|end)\{smallmatrix\}`)
	reEnvCasesAlias  = regexp.MustCompile(`\\(begin|end)\{[dr]cases\*?\}`)
	reCurrencyProse  = regexp.MustCompile(`^\d[\d,.]*[kKmMbB]?(?:\s+|-\s*)[A-Za-z]{2,}`)
	reShellParam     = regexp.MustCompile(`^\{[#!]?[A-Za-z_][A-Za-z0-9_]*(?:[:+\-=?][^}]*)?\}$`)
	reBracedWordSub  = regexp.MustCompile(`(_|\^)\{([A-Za-z]{2,})\}`)
)

// renderMath renders a LaTeX math expression in inline (text) or display mode,
// falling back to a clean Unicode representation when unsupported constructs
// prevent full AST parsing.
func renderMath(expr string, inline bool, termWidth int) (string, bool) {
	trimmed := strings.TrimSpace(expr)
	if trimmed == "" {
		return "", false
	}
	norm, boxed := preprocessLaTeX(trimmed)
	if strings.TrimSpace(norm) == "" {
		return "", false
	}

	st := termtex.Style{Inline: inline}
	if !inline {
		st.Width = displayMathWidth(termWidth)
		if boxed {
			// Leave 4 columns for "│ " and " │" box borders.
			st.Width = max(st.Width-4, 24)
		}
	}

	out, err := termtex.Render(norm, st)
	if err != nil {
		fb := fallbackMath(norm, inline)
		if fb == "" {
			return "", false
		}
		if boxed {
			fb = applyBox(fb, inline)
		}
		return fb, true
	}

	if inline {
		out = postprocessInlineMath(out)
	}
	if boxed {
		out = applyBox(out, inline)
	}
	return out, true
}

// preprocessLaTeX normalizes LaTeX aliases, unwraps outer \boxed{...} and
// equation wrappers, and strips color directives that have no meaning in plain
// Unicode math layout.
func preprocessLaTeX(s string) (string, bool) {
	s = strings.TrimSpace(s)
	boxed := false
	if inner, ok := unwrapWholeCommand(s, "boxed"); ok {
		s = strings.TrimSpace(inner)
		boxed = true
	} else if inner, ok := unwrapWholeCommand(s, "fbox"); ok {
		s = strings.TrimSpace(inner)
		boxed = true
	}

	s = reEnvEquation.ReplaceAllString(s, "")
	s = reEnvSmallMatrix.ReplaceAllString(s, `\$1{matrix}`)
	s = reEnvCasesAlias.ReplaceAllString(s, `\$1{cases}`)
	s = stripColorCommands(s)
	s = rewriteNestedBoxed(s)
	s = replaceLaTeXCommands(s)
	s = rewriteHalfOpenIntervals(s)
	return s, boxed
}

// rewriteHalfOpenIntervals converts mismatched interval delimiters like [0, 1)
// or (0, 1] into \lbrack / \rbrack / \lgroup / \rgroup so termtex renders them
// with proper Open/Close spacing instead of failing delimiter matching.
func rewriteHalfOpenIntervals(s string) string {
	type openTok struct {
		ch         byte
		idx        int
		braceDepth int
	}
	var stack []openTok
	replace := map[int]string{}
	braceDepth := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++
			for i < len(s) && isASCIILetterByte(s[i]) {
				i++
			}
			i--
		case '{':
			braceDepth++
		case '}':
			if braceDepth > 0 {
				braceDepth--
			}
		case '(', '[':
			stack = append(stack, openTok{ch: s[i], idx: i, braceDepth: braceDepth})
		case ')', ']':
			if len(stack) > 0 && stack[len(stack)-1].braceDepth == braceDepth {
				top := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				if (top.ch == '[' && s[i] == ')') || (top.ch == '(' && s[i] == ']') {
					if top.ch == '[' {
						replace[top.idx] = `\lbrack `
						replace[i] = `\rgroup `
					} else {
						replace[top.idx] = `\lgroup `
						replace[i] = `\rbrack `
					}
				}
			}
		}
	}
	if len(replace) == 0 {
		return s
	}
	var sb strings.Builder
	for i := 0; i < len(s); i++ {
		if rep, ok := replace[i]; ok {
			sb.WriteString(rep)
		} else {
			sb.WriteByte(s[i])
		}
	}
	return sb.String()
}

// unwrapWholeCommand checks if s is `\cmd{...}` spanning the entire string.
func unwrapWholeCommand(s, cmd string) (string, bool) {
	prefix := `\` + cmd
	if !strings.HasPrefix(s, prefix) {
		return "", false
	}
	i := len(prefix)
	if i < len(s) && isASCIILetterByte(s[i]) {
		return "", false
	}
	for i < len(s) && isMathSpace(s[i]) {
		i++
	}
	if i >= len(s) || s[i] != '{' {
		return "", false
	}
	end, ok := matchBraceGroup(s, i)
	if !ok || strings.TrimSpace(s[end+1:]) != "" {
		return "", false
	}
	return s[i+1 : end], true
}

func matchBraceGroup(s string, openIdx int) (int, bool) {
	if openIdx >= len(s) || s[openIdx] != '{' {
		return -1, false
	}
	depth := 1
	for i := openIdx + 1; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return i, true
			}
		}
	}
	return -1, false
}

// rewriteNestedBoxed rewrites inline/nested \boxed{expr} and \fbox{expr} to [expr].
func rewriteNestedBoxed(s string) string {
	for _, cmd := range []string{"boxed", "fbox"} {
		needle := `\` + cmd
		var sb strings.Builder
		i := 0
		for i < len(s) {
			pos := strings.Index(s[i:], needle)
			if pos < 0 {
				sb.WriteString(s[i:])
				break
			}
			pos += i
			sb.WriteString(s[i:pos])
			after := pos + len(needle)
			if after < len(s) && isASCIILetterByte(s[after]) {
				sb.WriteString(needle)
				i = after
				continue
			}
			cur := after
			for cur < len(s) && isMathSpace(s[cur]) {
				cur++
			}
			if cur < len(s) && s[cur] == '{' {
				if end, ok := matchBraceGroup(s, cur); ok {
					inner := rewriteNestedBoxed(s[cur+1 : end])
					sb.WriteByte('[')
					sb.WriteString(inner)
					sb.WriteByte(']')
					i = end + 1
					continue
				}
			}
			sb.WriteString(needle)
			i = after
		}
		s = sb.String()
	}
	return s
}

// stripColorCommands removes \color{...} and unwraps \textcolor{...}{body} → {body}.
func stripColorCommands(s string) string {
	if !strings.Contains(s, `\color`) && !strings.Contains(s, `\textcolor`) {
		return s
	}
	var sb strings.Builder
	i := 0
	for i < len(s) {
		if strings.HasPrefix(s[i:], `\textcolor`) && (i+10 >= len(s) || !isASCIILetterByte(s[i+10])) {
			cur := i + 10
			for cur < len(s) && isMathSpace(s[cur]) {
				cur++
			}
			if cur < len(s) && s[cur] == '{' {
				if end1, ok := matchBraceGroup(s, cur); ok {
					cur2 := end1 + 1
					for cur2 < len(s) && isMathSpace(s[cur2]) {
						cur2++
					}
					if cur2 < len(s) && s[cur2] == '{' {
						if end2, ok := matchBraceGroup(s, cur2); ok {
							sb.WriteByte('{')
							sb.WriteString(stripColorCommands(s[cur2+1 : end2]))
							sb.WriteByte('}')
							i = end2 + 1
							continue
						}
					}
				}
			}
		}
		if strings.HasPrefix(s[i:], `\color`) && (i+6 >= len(s) || !isASCIILetterByte(s[i+6])) {
			cur := i + 6
			for cur < len(s) && isMathSpace(s[cur]) {
				cur++
			}
			if cur < len(s) && s[cur] == '{' {
				if end, ok := matchBraceGroup(s, cur); ok {
					i = end + 1
					continue
				}
			}
		}
		sb.WriteByte(s[i])
		i++
	}
	return sb.String()
}

func replaceLaTeXCommands(s string) string {
	if strings.IndexByte(s, '\\') < 0 {
		return s
	}
	var sb strings.Builder
	sb.Grow(len(s))
	i := 0
	for i < len(s) {
		if s[i] != '\\' || i+1 >= len(s) || !isASCIILetterByte(s[i+1]) {
			sb.WriteByte(s[i])
			i++
			continue
		}
		j := i + 1
		for j < len(s) && isASCIILetterByte(s[j]) {
			j++
		}
		name := s[i+1 : j]
		replaced := false
		for _, a := range commandAliases {
			if name == a.cmd {
				sb.WriteString(a.repl)
				// Preserve separation when a replacement command precedes a letter.
				if strings.HasPrefix(a.repl, `\`) && j < len(s) && isASCIILetterByte(s[j]) {
					sb.WriteByte(' ')
				}
				replaced = true
				break
			}
		}
		if !replaced {
			sb.WriteString(s[i:j])
		}
		i = j
	}
	return sb.String()
}

// postprocessInlineMath drops redundant braces on multi-letter ASCII word
// scripts (e.g. λ_{CU} → λ_CU) when not followed by an identifier character
// that would make the script boundary ambiguous (λ_{CU}x stays braced).
func postprocessInlineMath(s string) string {
	locs := reBracedWordSub.FindAllStringSubmatchIndex(s, -1)
	if len(locs) == 0 {
		return s
	}
	var sb strings.Builder
	last := 0
	for _, m := range locs {
		start, end := m[0], m[1]
		sb.WriteString(s[last:start])
		nextRune, _ := utf8.DecodeRuneInString(s[end:])
		if nextRune != utf8.RuneError && (unicode.IsLetter(nextRune) || unicode.IsDigit(nextRune)) {
			sb.WriteString(s[start:end])
		} else {
			sb.WriteString(s[m[2]:m[3]])
			sb.WriteString(s[m[4]:m[5]])
		}
		last = end
	}
	sb.WriteString(s[last:])
	return sb.String()
}

// applyBox frames a rendered expression in a Unicode box (display) or brackets (inline).
func applyBox(rendered string, inline bool) string {
	if inline && strings.IndexByte(rendered, '\n') < 0 {
		return "[" + rendered + "]"
	}
	rows := strings.Split(rendered, "\n")
	maxW := 0
	for _, r := range rows {
		if w := visualWidth(r); w > maxW {
			maxW = w
		}
	}
	var sb strings.Builder
	sb.WriteString("┌" + strings.Repeat("─", maxW+2) + "┐\n")
	for _, r := range rows {
		pad := max(maxW-visualWidth(r), 0)
		sb.WriteString("│ " + r + strings.Repeat(" ", pad) + " │\n")
	}
	sb.WriteString("└" + strings.Repeat("─", maxW+2) + "┘")
	return sb.String()
}

var (
	reAnyBeginEnv = regexp.MustCompile(`\\begin\{[^}]*\}(?:\{[^}]*\})?`)
	reAnyEndEnv   = regexp.MustCompile(`\\end\{[^}]*\}`)
	reTextWrapCmd = regexp.MustCompile(`\\(?:text|textrm|textbf|textit|textsf|texttt|mathrm|mathbf|mathit|mathsf|mathtt|operatorname\*?)\{([^{}]*)\}`)
	reSimpleFrac  = regexp.MustCompile(`\\(?:d|t|c)?frac\s*\{([^{}]+)\}\s*\{([^{}]+)\}`)
	reSimpleSqrt  = regexp.MustCompile(`\\sqrt\s*(?:\[([^\]]+)\])?\s*\{([^{}]+)\}`)
)

var (
	fallbackSup = map[rune]rune{
		'0': '⁰', '1': '¹', '2': '²', '3': '³', '4': '⁴',
		'5': '⁵', '6': '⁶', '7': '⁷', '8': '⁸', '9': '⁹',
		'+': '⁺', '-': '⁻', '=': '⁼', '(': '⁽', ')': '⁾', 'n': 'ⁿ', 'i': 'ⁱ',
	}
	fallbackSub = map[rune]rune{
		'0': '₀', '1': '₁', '2': '₂', '3': '₃', '4': '₄',
		'5': '₅', '6': '⁶', '7': '₇', '8': '₈', '9': '₉',
		'+': '₊', '-': '₋', '=': '₌', '(': '₍', ')': '₎',
		'a': 'ₐ', 'e': 'ₑ', 'h': 'ₕ', 'i': 'ᵢ', 'j': 'ⱼ', 'k': 'ₖ',
		'l': 'ₗ', 'm': 'ₘ', 'n': 'ₙ', 'o': 'ₒ', 'p': 'ₚ', 'r': 'ᵣ',
		's': 'ₛ', 't': 'ₜ', 'u': 'ᵤ', 'v': 'ᵥ', 'x': 'ₓ',
	}
)

// fallbackMath produces a clean, readable Unicode fallback when an expression
// uses unsupported environments or malformed/incomplete syntax that termtex's
// strict parser rejects.
func fallbackMath(expr string, inline bool) string {
	// First try auto-closing unclosed brace groups (common in truncated streams).
	if balanced, added := closeUnbalancedBraces(expr); added > 0 {
		if out, err := termtex.Render(balanced, termtex.Style{Inline: inline}); err == nil {
			if inline {
				out = postprocessInlineMath(out)
			}
			return out
		}
	}

	cleaned := reAnyBeginEnv.ReplaceAllString(expr, "")
	cleaned = reAnyEndEnv.ReplaceAllString(cleaned, "")
	rawRows := strings.Split(cleaned, `\\`)
	var outRows []string
	for _, rawRow := range rawRows {
		rawRow = strings.TrimSpace(rawRow)
		if rawRow == "" {
			continue
		}
		cells := strings.Split(rawRow, "&")
		var outCells []string
		for _, cell := range cells {
			c := strings.TrimSpace(cell)
			if c == "" {
				continue
			}
			if r, err := termtex.Render(c, termtex.Style{Inline: true}); err == nil && strings.TrimSpace(r) != "" {
				outCells = append(outCells, postprocessInlineMath(r))
				continue
			}
			outCells = append(outCells, fallbackCell(c))
		}
		if len(outCells) > 0 {
			outRows = append(outRows, strings.Join(outCells, "  "))
		}
	}
	if len(outRows) == 0 {
		return fallbackCell(expr)
	}
	if inline {
		return strings.Join(outRows, "; ")
	}
	return strings.Join(outRows, "\n")
}

func closeUnbalancedBraces(s string) (string, int) {
	depth := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			if i+1 < len(s) {
				i++
			}
		case '{':
			depth++
		case '}':
			if depth > 0 {
				depth--
			}
		}
	}
	if depth <= 0 || depth > 8 {
		return s, 0
	}
	// Strip a dangling trailing backslash before closing braces.
	trimmed := s
	if strings.HasSuffix(trimmed, `\`) && !strings.HasSuffix(trimmed, `\\`) {
		trimmed = strings.TrimSuffix(trimmed, `\`)
	}
	return trimmed + strings.Repeat("}", depth), depth
}

func fallbackCell(s string) string {
	for range 3 {
		next := reTextWrapCmd.ReplaceAllString(s, "$1")
		next = reSimpleFrac.ReplaceAllString(next, "($1)/($2)")
		next = reSimpleSqrt.ReplaceAllStringFunc(next, func(m string) string {
			sub := reSimpleSqrt.FindStringSubmatch(m)
			if sub[1] != "" {
				return "^" + sub[1] + "√(" + sub[2] + ")"
			}
			return "√(" + sub[2] + ")"
		})
		if next == s {
			break
		}
		s = next
	}

	var sb strings.Builder
	i := 0
	for i < len(s) {
		if s[i] == '\\' && i+1 < len(s) {
			if isASCIILetterByte(s[i+1]) {
				j := i + 1
				for j < len(s) && isASCIILetterByte(s[j]) {
					j++
				}
				cmd := s[i+1 : j]
				switch cmd {
				case "left", "right", "middle", "big", "Big", "bigg", "Bigg", "limits", "nolimits", "displaystyle", "textstyle":
					// Drop sizing/modifier noise in fallback.
				default:
					if sym, err := termtex.Render(`\`+cmd, termtex.Style{Inline: true}); err == nil && sym != "" {
						sb.WriteString(sym)
					} else {
						sb.WriteString(cmd)
					}
					if j < len(s) && isASCIILetterByte(s[j]) {
						sb.WriteByte(' ')
					}
				}
				i = j
				continue
			}
			switch s[i+1] {
			case ',', ';', ':', ' ':
				sb.WriteByte(' ')
			case '!':
			case '|':
				sb.WriteString("‖")
			default:
				sb.WriteByte(s[i+1])
			}
			i += 2
			continue
		}
		if (s[i] == '^' || s[i] == '_') && i+1 < len(s) {
			m := fallbackSup
			if s[i] == '_' {
				m = fallbackSub
			}
			r, sz := utf8.DecodeRuneInString(s[i+1:])
			if mapped, ok := m[r]; ok {
				sb.WriteRune(mapped)
				i += 1 + sz
				continue
			}
		}
		if s[i] == '{' || s[i] == '}' {
			i++
			continue
		}
		sb.WriteByte(s[i])
		i++
	}
	return strings.Join(strings.Fields(sb.String()), " ")
}

// --- Markdown + LaTeX Delimiter Scanner ---

type inlineSegKind uint8

const (
	segText inlineSegKind = iota
	segCode
	segInlineMath
	segDisplayMath
)

type inlineSeg struct {
	kind inlineSegKind
	text string
}

func isMathSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r'
}

func isASCIILetterByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func isWordByte(b byte) bool {
	return isASCIILetterByte(b) || (b >= '0' && b <= '9') || b == '_'
}

// isEscapedAt reports whether s[i] is preceded by an odd number of backslashes.
func isEscapedAt(s string, i int) bool {
	n := 0
	for k := i - 1; k >= 0 && s[k] == '\\'; k-- {
		n++
	}
	return n%2 == 1
}

// findBackslashCloser finds an unescaped `\closeChar` (e.g. `\)` or `\]`) in s[from:].
func findBackslashCloser(s string, from int, closeChar byte) int {
	for k := from; k+1 < len(s); k++ {
		if s[k] == '\\' && s[k+1] == closeChar && !isEscapedAt(s, k) {
			return k
		}
	}
	return -1
}

// findDoubleDollarCloser finds an unescaped `$$` in s[from:].
func findDoubleDollarCloser(s string, from int) int {
	for k := from; k+1 < len(s); k++ {
		if s[k] == '$' && s[k+1] == '$' && !isEscapedAt(s, k) {
			if k+2 < len(s) && s[k+2] >= '0' && s[k+2] <= '9' {
				continue
			}
			return k
		}
	}
	return -1
}

// findInlineDollarClose finds the closing `$` for an inline math span starting
// at s[openIdx] on a single line. Mirrors GitHub/Pandoc math rules and rejects
// closers followed by word characters, `{`, or `$` so shell variables ($HOME:$PATH,
// "$FOO" "$BAR") and currency ($5-$10, $100/$month) are never misread as math.
func findInlineDollarClose(s string, openIdx int) int {
	for j := openIdx + 1; j < len(s); j++ {
		c := s[j]
		if c == '\n' || c == '`' {
			return -1
		}
		if c == '\\' && j+1 < len(s) {
			j++
			continue
		}
		if c != '$' {
			continue
		}
		if j == openIdx+1 {
			return -1
		}
		if isMathSpace(s[j-1]) {
			continue
		}
		if j+1 < len(s) && (isWordByte(s[j+1]) || s[j+1] == '{' || s[j+1] == '$') {
			if s[j+1] == '$' {
				return -1
			}
			continue
		}
		return j
	}
	return -1
}

// looksLikeValidInlineDollarMath guards against accidental prose/currency/shell
// matches between two distant `$` characters on the same line.
func looksLikeValidInlineDollarMath(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return false
	}
	// Reject POSIX shell parameter expansion (${FOO}, ${FOO:-default}).
	if reShellParam.MatchString(trimmed) {
		return false
	}
	hasBackslash := strings.IndexByte(trimmed, '\\') >= 0
	hasMathCue := hasBackslash || strings.ContainsAny(trimmed, "^_={}≤≥≠≈≡±×÷→←↦∈∉⊂⊆∪∩∀∃∑∏∫√")
	if !hasMathCue && reCurrencyProse.MatchString(trimmed) {
		return false
	}
	// Reject unbalanced braces or brackets unless explicit delimiter sizing is used.
	if !strings.Contains(trimmed, `\left`) && !strings.Contains(trimmed, `\right`) {
		braces := 0
		brackets := 0
		for i := 0; i < len(trimmed); i++ {
			switch trimmed[i] {
			case '\\':
				i++
			case '{':
				braces++
			case '}':
				braces--
				if braces < 0 {
					return false
				}
			case '(', '[':
				brackets++
			case ')', ']':
				brackets--
				if brackets < 0 {
					return false
				}
			}
		}
		if braces != 0 || brackets != 0 {
			return false
		}
	}
	return true
}

func looksLikeShellDoubleDollarProse(expr string) bool {
	if strings.IndexByte(expr, ' ') < 0 {
		return false
	}
	if strings.ContainsAny(expr, `\^_={}+*<>0123456789`) {
		return false
	}
	words := strings.Fields(expr)
	return len(words) >= 3
}

// scanInlineSegments tokenizes one line of Markdown into text, inline-code,
// inline-math, and single-line display-math segments.
func scanInlineSegments(s string) []inlineSeg {
	var segs []inlineSeg
	var textBuf strings.Builder
	flushText := func() {
		if textBuf.Len() > 0 {
			segs = append(segs, inlineSeg{kind: segText, text: textBuf.String()})
			textBuf.Reset()
		}
	}

	n := len(s)
	i := 0
	for i < n {
		c := s[i]

		// Inline code span: `...` or ``...``
		if c == '`' && !isEscapedAt(s, i) {
			runLen := 0
			for i+runLen < n && s[i+runLen] == '`' {
				runLen++
			}
			closeIdx := findBacktickClose(s, i+runLen, runLen)
			if closeIdx >= 0 {
				flushText()
				inner := s[i+runLen : closeIdx]
				if len(inner) >= 2 && inner[0] == ' ' && inner[len(inner)-1] == ' ' && strings.TrimSpace(inner) != "" {
					inner = inner[1 : len(inner)-1]
				}
				segs = append(segs, inlineSeg{kind: segCode, text: inner})
				i = closeIdx + runLen
				continue
			}
			textBuf.WriteString(s[i : i+runLen])
			i += runLen
			continue
		}

		// Escaped dollar or \(...\) / \[...\]
		if c == '\\' && i+1 < n && !isEscapedAt(s, i) {
			next := s[i+1]
			if next == '$' {
				textBuf.WriteByte('$')
				i += 2
				continue
			}
			if next == '(' {
				if end := findBackslashCloser(s, i+2, ')'); end >= 0 {
					if expr := strings.TrimSpace(s[i+2 : end]); expr != "" {
						flushText()
						segs = append(segs, inlineSeg{kind: segInlineMath, text: expr})
						i = end + 2
						continue
					}
				}
			}
			if next == '[' && (i == 0 || !isWordByte(s[i-1])) {
				if end := findBackslashCloser(s, i+2, ']'); end >= 0 {
					// Do not mistake escaped Markdown links \[label\](url) for display math.
					if end+2 >= n || (s[end+2] != '(' && s[end+2] != '[') {
						if expr := strings.TrimSpace(s[i+2 : end]); expr != "" {
							flushText()
							segs = append(segs, inlineSeg{kind: segDisplayMath, text: expr})
							i = end + 2
							continue
						}
					}
				}
			}
			textBuf.WriteString(s[i : i+2])
			i += 2
			continue
		}

		// Single-line display math: $$...$$
		if c == '$' && i+1 < n && s[i+1] == '$' && !isEscapedAt(s, i) {
			if end := findDoubleDollarCloser(s, i+2); end >= 0 {
				expr := strings.TrimSpace(s[i+2 : end])
				if expr != "" && !looksLikeShellDoubleDollarProse(expr) {
					flushText()
					segs = append(segs, inlineSeg{kind: segDisplayMath, text: expr})
					i = end + 2
					continue
				}
			}
			textBuf.WriteString("$$")
			i += 2
			continue
		}

		// Inline math: $...$
		if c == '$' && !isEscapedAt(s, i) {
			prevWord := i > 0 && (isWordByte(s[i-1]) || s[i-1] == '$')
			if !prevWord && i+1 < n && !isMathSpace(s[i+1]) {
				if end := findInlineDollarClose(s, i); end >= 0 {
					raw := s[i+1 : end]
					if looksLikeValidInlineDollarMath(raw) {
						flushText()
						segs = append(segs, inlineSeg{kind: segInlineMath, text: raw})
						i = end + 1
						continue
					}
				}
			}
			textBuf.WriteByte('$')
			i++
			continue
		}

		textBuf.WriteByte(c)
		i++
	}
	flushText()
	return segs
}

func findBacktickClose(s string, from, runLen int) int {
	i := from
	for i < len(s) {
		pos := strings.IndexByte(s[i:], '`')
		if pos < 0 {
			return -1
		}
		pos += i
		n := 0
		for pos+n < len(s) && s[pos+n] == '`' {
			n++
		}
		if n == runLen {
			return pos
		}
		i = pos + n
	}
	return -1
}

// multilineMathOpen describes an unclosed display/inline math delimiter on a line.
type multilineMathOpen struct {
	delim      string // "$$", `\]`, or `\)`
	prefix     string // prose before the opener on the same line
	initial    string // math content after the opener on the same line
	standalone bool   // true when the opener occupied the start of the line (no prose prefix)
}

// findMultilineMathOpen inspects one line (outside a code fence) for an unclosed
// `$$`, `\[`, or `\(` delimiter that continues onto subsequent lines.
func findMultilineMathOpen(line string) (multilineMathOpen, bool) {
	n := len(line)
	i := 0
	for i < n {
		c := line[i]
		if c == '`' && !isEscapedAt(line, i) {
			runLen := 0
			for i+runLen < n && line[i+runLen] == '`' {
				runLen++
			}
			if closeIdx := findBacktickClose(line, i+runLen, runLen); closeIdx >= 0 {
				i = closeIdx + runLen
				continue
			}
			i += runLen
			continue
		}
		if c == '\\' && i+1 < n && !isEscapedAt(line, i) {
			next := line[i+1]
			if next == '$' {
				i += 2
				continue
			}
			if next == '[' && (i == 0 || !isWordByte(line[i-1])) {
				if end := findBackslashCloser(line, i+2, ']'); end >= 0 {
					i = end + 2
					continue
				}
				prefix := line[:i]
				return multilineMathOpen{
					delim:      `\]`,
					prefix:     prefix,
					initial:    line[i+2:],
					standalone: isBlankOrMarkerPrefix(prefix),
				}, true
			}
			if next == '(' {
				if end := findBackslashCloser(line, i+2, ')'); end >= 0 {
					i = end + 2
					continue
				}
				after := line[i+2:]
				if strings.TrimSpace(after) == "" || strings.ContainsAny(after, `\^_={}+-`) {
					return multilineMathOpen{
						delim:   `\)`,
						prefix:  line[:i],
						initial: after,
					}, true
				}
			}
			i += 2
			continue
		}
		if c == '$' && i+1 < n && line[i+1] == '$' && !isEscapedAt(line, i) {
			if end := findDoubleDollarCloser(line, i+2); end >= 0 {
				i = end + 2
				continue
			}
			prefix := line[:i]
			after := line[i+2:]
			atLineStart := isBlankOrMarkerPrefix(prefix)
			atLineEnd := strings.TrimSpace(after) == ""
			afterHasMath := strings.ContainsAny(after, `\^_={}`)
			if atLineStart || atLineEnd || afterHasMath {
				return multilineMathOpen{
					delim:      "$$",
					prefix:     prefix,
					initial:    after,
					standalone: atLineStart,
				}, true
			}
			i += 2
			continue
		}
		if c == '$' && !isEscapedAt(line, i) {
			prevWord := i > 0 && (isWordByte(line[i-1]) || line[i-1] == '$')
			if !prevWord && i+1 < n && !isMathSpace(line[i+1]) {
				if end := findInlineDollarClose(line, i); end >= 0 && looksLikeValidInlineDollarMath(line[i+1:end]) {
					i = end + 1
					continue
				}
			}
		}
		i++
	}
	return multilineMathOpen{}, false
}

func isBlankOrMarkerPrefix(prefix string) bool {
	t := strings.TrimSpace(prefix)
	if t == "" || t == "-" || t == "*" || t == "+" || t == ">" {
		return true
	}
	return false
}

// findMultilineMathClose locates the closing delimiter (`$$`, `\]`, or `\)`) on line.
func findMultilineMathClose(line, delim string) int {
	switch delim {
	case "$$":
		return findDoubleDollarCloser(line, 0)
	case `\]`:
		return findBackslashCloser(line, 0, ']')
	case `\)`:
		return findBackslashCloser(line, 0, ')')
	default:
		return -1
	}
}

// formatReasoningSnippet renders the latest meaningful thought or display equation
// from the streamed reasoning tail as ANSI-styled Markdown/LaTeX for the live region.
func formatReasoningSnippet(tail string, termWidth int) string {
	t := strings.TrimSpace(tail)
	if t == "" {
		return ""
	}
	w := max(termWidth-6, 30)
	dimSGR := ansiSGR(theme.Active().Palette.Dim, false)

	// Check if the reasoning tail ends in a completed or in-progress display math block.
	if disp, ok := trailingReasoningDisplayMath(t, w); ok && disp != "" {
		return dimSGR + disp + sgrReset
	}

	lines := strings.Split(t, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		raw := strings.TrimSpace(lines[i])
		if m := mdHeader.FindStringSubmatch(raw); m != nil {
			raw = strings.TrimSpace(m[1])
		} else if m := mdBullet.FindStringSubmatch(raw); m != nil {
			raw = strings.TrimSpace(m[2])
		}
		// Vendor reasoning summaries often emit standalone "**Section Title**" headers;
		// unwrap whole-line bold wrappers so headings stay normal-weight muted text while
		// keeping inline **bold** emphasis inside sentences.
		if strings.HasPrefix(raw, "**") && strings.HasSuffix(raw, "**") && len(raw) > 4 && !strings.Contains(raw[2:len(raw)-2], "**") {
			raw = strings.TrimSpace(raw[2 : len(raw)-2])
		}
		if raw == "" || raw == "$$" || raw == `\[` || raw == `\]` {
			continue
		}
		rendered := strings.Join(renderInlineLines(raw, dimSGR, w), "\n")
		if strings.TrimSpace(stripSGR(rendered)) != "" {
			return dimSGR + rendered + sgrReset
		}
	}
	return ""
}

func trailingReasoningDisplayMath(t string, width int) (string, bool) {
	// Closed $$...$$ at the tail.
	if strings.HasSuffix(t, "$$") && len(t) >= 4 && !isEscapedAt(t, len(t)-2) {
		if open := matchingDoubleDollarOpen(t); open >= 0 {
			expr := strings.TrimSpace(t[open+2 : len(t)-2])
			if expr != "" && !looksLikeShellDoubleDollarProse(expr) {
				if out, ok := renderMath(expr, false, width+6); ok {
					return out, true
				}
			}
		}
	}
	// Closed \[...\] at the tail.
	if strings.HasSuffix(t, `\]`) && len(t) >= 4 && !isEscapedAt(t, len(t)-2) {
		body := t[:len(t)-2]
		if open := lastUnescapedBackslashOpen(body, '['); open >= 0 && (open == 0 || !isWordByte(body[open-1])) {
			if expr := strings.TrimSpace(body[open+2:]); expr != "" {
				if out, ok := renderMath(expr, false, width+6); ok {
					return out, true
				}
			}
		}
	}
	// In-progress unclosed $$ or \[ block at the tail while streaming.
	if open := unclosedDoubleDollarOpen(t); open >= 0 {
		prefix := lastLineBefore(t[:open])
		after := t[open+2:]
		if isBlankOrMarkerPrefix(prefix) || strings.IndexByte(after, '\n') >= 0 {
			expr := strings.TrimSpace(after)
			if expr == "" {
				return "", false // bare opening "$$" just arrived; show preceding prose line
			}
			if out, ok := renderMath(expr, false, width+6); ok {
				return out, true
			}
		}
	}
	if open := lastUnescapedBackslashOpen(t, '['); open >= 0 && (open == 0 || !isWordByte(t[open-1])) {
		if findBackslashCloser(t, open+2, ']') < 0 {
			expr := strings.TrimSpace(t[open+2:])
			if expr == "" {
				return "", false
			}
			if out, ok := renderMath(expr, false, width+6); ok {
				return out, true
			}
		}
	}
	return "", false
}

// doubleDollarPositions returns byte offsets of all unescaped $$ tokens outside inline code.
func doubleDollarPositions(s string) []int {
	var pos []int
	for i := 0; i+1 < len(s); {
		if s[i] == '`' && !isEscapedAt(s, i) {
			runLen := 0
			for i+runLen < len(s) && s[i+runLen] == '`' {
				runLen++
			}
			if closeIdx := findBacktickClose(s, i+runLen, runLen); closeIdx >= 0 {
				i = closeIdx + runLen
				continue
			}
			i += runLen
			continue
		}
		if s[i] == '$' && s[i+1] == '$' && !isEscapedAt(s, i) {
			pos = append(pos, i)
			i += 2
			continue
		}
		i++
	}
	return pos
}

func matchingDoubleDollarOpen(s string) int {
	pos := doubleDollarPositions(s)
	if len(pos) >= 2 && len(pos)%2 == 0 && pos[len(pos)-1] == len(s)-2 {
		return pos[len(pos)-2]
	}
	return -1
}

func unclosedDoubleDollarOpen(s string) int {
	pos := doubleDollarPositions(s)
	if len(pos)%2 == 1 {
		return pos[len(pos)-1]
	}
	return -1
}

func lastUnescapedBackslashOpen(s string, ch byte) int {
	for i := len(s) - 2; i >= 0; i-- {
		if s[i] == '\\' && s[i+1] == ch && !isEscapedAt(s, i) {
			return i
		}
	}
	return -1
}

func lastLineBefore(s string) string {
	if nl := strings.LastIndexByte(s, '\n'); nl >= 0 {
		return s[nl+1:]
	}
	return s
}
