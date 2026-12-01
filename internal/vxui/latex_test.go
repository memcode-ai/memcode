package vxui

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/memcode-ai/vaxis/ui"
	"github.com/memcode-ai/vaxis/ui/uitest"

	"github.com/memcode-ai/memcode/internal/agent/permissions"
	"github.com/memcode-ai/memcode/internal/agent/runtime"
	"github.com/memcode-ai/memcode/internal/llm"
	"github.com/memcode-ai/memcode/internal/statedir"
	"github.com/memcode-ai/memcode/internal/store"
	"github.com/memcode-ai/memcode/internal/theme"
	"github.com/memcode-ai/memcode/internal/wire"
)

func TestInlineMathRendering(t *testing.T) {
	theme.Set("aurora")
	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "lambda_text_subscript",
			in:   `Closed 6-primitive $\lambda_{\text{CU}}$ preserved;`,
			want: "Closed 6-primitive λ_CU preserved;",
		},
		{
			name: "lambda_subscript_before_var_keeps_braces",
			in:   `Term $\lambda_{\text{CU}}x$ applies`,
			want: "Term λ_{CU}x applies",
		},
		{
			name: "big_o_superscript",
			in:   `Runs in $O(n^2)$ time and \(O(n \log n)\) space.`,
			want: "Runs in O(n²) time and O(n log n) space.",
		},
		{
			name: "greek_operators_quantifiers",
			in:   `$\forall \varepsilon > 0, \exists \delta > 0 \colon \nexists y \notin \mathbb{R}$`,
			want: "∀ε > 0, ∃δ > 0: ∄ y ∉ ℝ",
		},
		{
			name: "inline_fraction_and_roots",
			in:   `Roots $\frac{-b \pm \sqrt{b^2 - 4ac}}{2a}$ and $\sqrt[3]{x}$`,
			want: "Roots (-b ± √(b² - 4ac))/(2a) and ³√x",
		},
		{
			name: "semantic_brackets_and_half_open_interval",
			in:   `Denotation $\llbracket e \rrbracket \in [0, 1)$`,
			want: "Denotation ⟦e⟧ ∈ [0, 1)",
		},
		{
			name: "inline_sum_side_limits",
			in:   `Sum $\sum_{i=1}^{n} x_i^2$ converges`,
			want: "Sum ∑ᵢ₌₁ⁿ xᵢ² converges",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := stripSGR(mdToANSI(tc.in))
			if got != tc.want {
				t.Errorf("mdToANSI(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestDisplayMathMultilineLayout(t *testing.T) {
	theme.Set("aurora")

	// Quadratic formula via multiline $$...$$
	quad := "Quadratic:\n$$\n\\frac{-b \\pm \\sqrt{b^2 - 4ac}}{2a}\n$$\nDone."
	got := stripSGR(renderMarkdownBlock(quad, 80))
	for _, wantSub := range []string{"  Quadratic:", "-b ± √(b² - 4ac)", "────────────────", "2a", "  Done."} {
		if !strings.Contains(got, wantSub) {
			t.Errorf("rendered quadratic block missing %q:\n%s", wantSub, got)
		}
	}
	if strings.Contains(got, `\frac`) || strings.Contains(got, "$$") {
		t.Errorf("raw LaTeX leaked in display block:\n%s", got)
	}

	// Verify 2D alignment: numerator and fraction bar start at the exact same column.
	var numCol, barCol int = -1, -1
	for _, ln := range strings.Split(got, "\n") {
		if idx := strings.Index(ln, "-b"); idx >= 0 {
			numCol = idx
		}
		if idx := strings.Index(ln, "────"); idx >= 0 {
			barCol = idx
		}
	}
	if numCol < 0 || numCol != barCol {
		t.Errorf("fraction numerator col (%d) != bar col (%d):\n%s", numCol, barCol, got)
	}

	// Matrix + cases via \[...\]
	mat := "\\[\n\\begin{bmatrix} a & b \\\\ c & d \\end{bmatrix}\n\\]"
	gotMat := stripSGR(renderMarkdownBlock(mat, 80))
	if !strings.Contains(gotMat, "⎡") || !strings.Contains(gotMat, "⎣") || !strings.Contains(gotMat, "a") || !strings.Contains(gotMat, "d") {
		t.Errorf("matrix display block did not render tall brackets:\n%s", gotMat)
	}

	// Boxed display equation
	boxed := "$$\n\\boxed{E = mc^2}\n$$"
	gotBox := stripSGR(renderMarkdownBlock(boxed, 80))
	if !strings.Contains(gotBox, "┌") || !strings.Contains(gotBox, "│ E = mc² │") || !strings.Contains(gotBox, "┘") {
		t.Errorf("boxed display equation malformed:\n%s", gotBox)
	}
}

func TestStreamedMathChunkEquivalence(t *testing.T) {
	theme.Set("aurora")
	doc := strings.Join([]string{
		"## Analysis of $\\lambda_{\\text{CU}}$",
		"",
		"Inline bound $O(n^2)$ and \\(\\forall x \\in \\mathbb{R}, x^2 \\geq 0\\).",
		"",
		"$$",
		"\\sum_{i=1}^{n} i = \\frac{n(n+1)}{2}",
		"$$",
		"",
		"\\[",
		"\\begin{pmatrix} 1 & 2 \\\\ 3 & 4 \\end{pmatrix}",
		"\\]",
		"",
		"Final $\\alpha + \\beta$ without trailing newline",
	}, "\n")

	want := renderMarkdownBlock(doc, 80)

	for _, step := range []int{1, 2, 3, 5, 11, 29} {
		var s appState
		s.width = 80
		s.lastBlank = true
		var parts []string
		for i := 0; i < len(doc); i += step {
			end := min(i+step, len(doc))
			if out := s.absorbOutput(doc[i:end]); out != "" {
				parts = append(parts, out)
			}
		}
		if rem := s.flushOutput(); rem != "" {
			parts = append(parts, rem)
		}
		got := strings.Join(parts, "\n")
		if got != want {
			t.Fatalf("chunk size %d diverged from full-block render:\ngot:\n%q\nwant:\n%q", step, got, want)
		}
	}
}

func TestIncompleteStreamedMathFallback(t *testing.T) {
	theme.Set("aurora")
	var s appState
	s.width = 80
	s.lastBlank = true

	// Simulate an interrupted turn mid-display-equation (missing closing brace and closing $$).
	if out := s.absorbOutput("$$\n\\lambda_{\\text{CU}"); out != "" {
		t.Fatalf("unclosed multiline math emitted prematurely: %q", out)
	}
	flushed := stripSGR(s.flushOutput())
	if !strings.Contains(flushed, "λ") || !strings.Contains(flushed, "CU") {
		t.Fatalf("expected readable fallback on truncated display math, got %q", flushed)
	}
	if strings.Contains(flushed, `\lambda`) || strings.Contains(flushed, `\text`) {
		t.Fatalf("raw LaTeX commands leaked in truncated math flush: %q", flushed)
	}
}

func TestCurrencyShellEscapesAndCodeNotMisinterpreted(t *testing.T) {
	theme.Set("aurora")
	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "single_currency",
			in:   "The plan costs $20 per month.",
			want: "The plan costs $20 per month.",
		},
		{
			name: "multiple_currency_amounts",
			in:   "Prices rose from $5 to $10, or ($20-$30) and $1,000.00–$2,500.00/mo.",
			want: "Prices rose from $5 to $10, or ($20-$30) and $1,000.00–$2,500.00/mo.",
		},
		{
			name: "currency_slash_and_paren_words",
			in:   "Save $100/$month or pay $10/seat ($total).",
			want: "Save $100/$month or pay $10/seat ($total).",
		},
		{
			name: "currency_prose_with_trailing_dollar",
			in:   "Get $50 off — use code SAVE$!",
			want: "Get $50 off — use code SAVE$!",
		},
		{
			name: "currency_unbalanced_paren_dollar",
			in:   "It costs $10 (in US$)!",
			want: "It costs $10 (in US$)!",
		},
		{
			name: "shell_path_concatenation",
			in:   "Run export PATH=$HOME/bin:$PATH in your shell.",
			want: "Run export PATH=$HOME/bin:$PATH in your shell.",
		},
		{
			name: "shell_quoted_variables",
			in:   `Check echo "$FOO" "$BAR" and ${BAZ}:${QUX} and $HOME_DIR.`,
			want: `Check echo "$FOO" "$BAR" and ${BAZ}:${QUX} and $HOME_DIR.`,
		},
		{
			name: "shell_double_dollar_pid",
			in:   "In POSIX sh, $$ expands to the current PID.",
			want: "In POSIX sh, $$ expands to the current PID.",
		},
		{
			name: "escaped_dollars",
			in:   `Escaped \$5 and \$10 or \$\lambda\$ stay literal.`,
			want: `Escaped $5 and $10 or $\lambda$ stay literal.`,
		},
		{
			name: "inline_code_protects_math_and_emphasis",
			in:   "Use `$HOME/bin:$PATH` and `$\\lambda_{\\text{CU}}$` and `a * b * c`.",
			want: `Use $HOME/bin:$PATH and $\lambda_{\text{CU}}$ and a * b * c.`,
		},
		{
			name: "escaped_markdown_link_and_index",
			in:   `See \[docs\](https://example.com) and arr\[0\].`,
			want: `See \[docs\](https://example.com) and arr\[0\].`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := stripSGR(mdToANSI(tc.in))
			if got != tc.want {
				t.Errorf("mdToANSI(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestCodeFencesPreserveRawLaTeXAndShell(t *testing.T) {
	theme.Set("aurora")
	block := strings.Join([]string{
		"```sh",
		"export PATH=$HOME/bin:$PATH",
		"echo $\\lambda_{\\text{CU}}$",
		"$$E = mc^2$$",
		"```",
		"",
		"~~~tex",
		"\\[ \\frac{1}{2} \\]",
		"~~~",
	}, "\n")

	got := stripSGR(renderMarkdownBlock(block, 80))
	for _, want := range []string{
		"▏ export PATH=$HOME/bin:$PATH",
		`▏ echo $\lambda_{\text{CU}}$`,
		"▏ $$E = mc^2$$",
		`▏ \[ \frac{1}{2} \]`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("code fence altered raw content; missing %q in:\n%s", want, got)
		}
	}
}

func TestUnsupportedLaTeXConstructsReadableFallback(t *testing.T) {
	theme.Set("aurora")

	// Unknown command inside inline math degrades gracefully while keeping Greek symbols.
	inline := stripSGR(mdToANSI(`Apply $\customop{\alpha + \beta}$ here.`))
	if !strings.Contains(inline, "customop") || !strings.Contains(inline, "α + β") {
		t.Errorf("unexpected unknown-command fallback: %q", inline)
	}

	// Unsupported environment degrades to clean rows without \begin/\end boilerplate.
	env := "$$\n\\begin{tikzcd}\n\\alpha \\to \\beta & \\gamma \\\\\n\\delta & \\Omega\n\\end{tikzcd}\n$$"
	gotEnv := stripSGR(renderMarkdownBlock(env, 80))
	if strings.Contains(gotEnv, "tikzcd") || strings.Contains(gotEnv, `\begin`) {
		t.Errorf("unsupported environment leaked boilerplate:\n%s", gotEnv)
	}
	if !strings.Contains(gotEnv, "α → β") || !strings.Contains(gotEnv, "Ω") {
		t.Errorf("unsupported environment dropped math symbols:\n%s", gotEnv)
	}

	// Malformed double subscript still yields readable Unicode fallback.
	mal := stripSGR(mdToANSI(`Malformed $\lambda_1_2 + \infty$ test`))
	if !strings.Contains(mal, "λ") || !strings.Contains(mal, "∞") || strings.Contains(mal, `\lambda`) {
		t.Errorf("malformed expression did not fall back cleanly: %q", mal)
	}
}

func TestUnicodeWidthANSIStylingTablesAndResize(t *testing.T) {
	theme.Set("aurora")

	// Combining accents (\hat{x} = 'x' + U+0302) must measure as 1 terminal column.
	hat, ok := renderMath(`\hat{x}`, true, 80)
	if !ok || visualWidth(hat) != 1 {
		t.Fatalf("visualWidth(\\hat{x} = %q) = %d, want 1", hat, visualWidth(hat))
	}

	// Markdown heading and bold preserve ANSI styling around rendered math.
	hdr := mdToANSI(`## Complexity $O(n^2)$ after ` + "`init`" + ` step`)
	if stripSGR(hdr) != "Complexity O(n²) after init step" {
		t.Fatalf("heading plain text = %q", stripSGR(hdr))
	}
	if !strings.ContainsRune(hdr, 0x1b) {
		t.Fatal("heading lost ANSI styling")
	}
	bold := mdToANSI(`**Bound $\lambda_{\text{CU}}$ holds**`)
	if !strings.Contains(bold, "\x1b[1m") || stripSGR(bold) != "Bound λ_CU holds" {
		t.Fatalf("bold math styling wrong: %q (plain=%q)", bold, stripSGR(bold))
	}

	// Markdown table with pipes inside math ($|x|$) must not split cells on |x|.
	tbl := stripSGR(mdToANSI(`| Expr | $\|x\| + |y|$ |`))
	if tbl != "Expr   ‖x‖ + |y|" {
		t.Fatalf("table with math bars = %q, want %q", tbl, "Expr   ‖x‖ + |y|")
	}

	// Wide display derivation wraps to fit narrower terminal width on resize.
	longEq := "$$\na_1 + a_2 + a_3 + a_4 = b_1 + b_2 + b_3 + b_4 = c_1 + c_2 + c_3 + c_4\n$$"
	wide := stripSGR(renderMarkdownBlock(longEq, 120))
	narrow := stripSGR(renderMarkdownBlock(longEq, 42))
	if strings.Count(narrow, "\n") <= strings.Count(wide, "\n") {
		t.Fatalf("expected narrow terminal width to break display equation into more rows:\nwide:\n%s\nnarrow:\n%s", wide, narrow)
	}
}

func TestLiveReasoningRowRendersMathAndReflowsOnResize(t *testing.T) {
	theme.Set("aurora")
	sess := newTestSession(t)

	var as *appState
	app := uitest.New(&stateCapture{
		appWidget: appWidget{ctx: context.Background(), sess: sess, themeName: "aurora"},
		state:     &as,
	})
	app.Pump(80, 24)

	// Mark turn busy and stream reasoning chunks split mid-LaTeX command.
	as.SetState(func() {
		as.setBusy(runtime.OwnerTurn)
		as.turnStart = time.Now()
	})
	sess.AppendReasoningForTest(`Checking $\lam`)
	as.SetState(func() {})
	app.Pump(80, 24)
	sess.AppendReasoningForTest(`bda_{\text{CU}}$ in $O(n^2)$`)
	as.SetState(func() {})
	app.Pump(80, 24)

	if !app.Contains("λ_CU in O(n²)") {
		t.Fatalf("live reasoning row did not render streamed inline math:\n%s", app.Text())
	}

	// Inline code backticks, bold, italic, and underline in reasoning blocks render
	// properly while keeping EVERY reasoning span uniformly in muted dim color!
	sess.AppendReasoningForTest("\nExpanded `CLUKnowledgeBase` for *italic* and <u>underlined</u> `@property` in **clu_kb.py**")
	as.SetState(func() {})
	app.Pump(80, 24)
	if !app.Contains("Expanded CLUKnowledgeBase for italic and underlined @property in clu_kb.py") || app.Contains("`CLUKnowledgeBase`") || app.Contains("<u>") {
		t.Fatalf("live reasoning row did not render inline markdown backticks/bold/italic/underline:\n%s", app.Text())
	}
	rt := as.reasoningRow().(ui.RichText)
	sawBold, sawItalic, sawUnderline := false, false, false
	for _, sp := range rt.Spans[1:] { // skip leading "  ↳ " marker
		if sp.Style.Foreground != as.sty.dim.Foreground {
			t.Fatalf("reasoning span %q changed foreground color (%v != dim %v)", sp.Text, sp.Style.Foreground, as.sty.dim.Foreground)
		}
		if sp.Style.Attribute&ui.AttrBold != 0 {
			sawBold = true
		}
		if sp.Style.Attribute&ui.AttrItalic != 0 {
			sawItalic = true
		}
		if sp.Style.UnderlineStyle != 0 {
			sawUnderline = true
		}
	}
	if !sawBold || !sawItalic || !sawUnderline {
		t.Fatalf("reasoning row lost text attributes: bold=%v italic=%v underline=%v", sawBold, sawItalic, sawUnderline)
	}

	// Stream a display math block in reasoning and resize the terminal.
	sess.AppendReasoningForTest("\n$$\n\\frac{a + b}{2c}\n$$")
	as.SetState(func() {})
	app.Pump(80, 24)
	if !app.Contains("a + b") || !app.Contains("─────") || !app.Contains("2c") {
		t.Fatalf("live reasoning row did not render display fraction:\n%s", app.Text())
	}
	app.Pump(44, 24)
	if !app.Contains("a + b") || !app.Contains("2c") {
		t.Fatalf("live reasoning row lost rendered math after terminal resize:\n%s", app.Text())
	}
}

type recordingMathProvider struct {
	mu       sync.Mutex
	requests []wire.Request
	replies  []string
}

func (p *recordingMathProvider) Complete(_ context.Context, r wire.Request) (wire.Response, error) {
	p.mu.Lock()
	idx := len(p.requests)
	p.requests = append(p.requests, r)
	reply := "Confirmed."
	if idx < len(p.replies) {
		reply = p.replies[idx]
	}
	p.mu.Unlock()
	return wire.Response{
		StopReason: "end_turn",
		Blocks:     []wire.Block{{Type: "text", Text: reply}},
	}, nil
}

func TestPresentationOnlyPreservesRawMarkdownAndBlankResume(t *testing.T) {
	theme.Set("aurora")
	t.Setenv("MEMCODE_API_TOKEN", "memcode_test_token")

	rawReply := "Closed 6-primitive $\\lambda_{\\text{CU}}$ preserved in $O(n^2)$:\n\n$$\nE = mc^2\n$$"
	prov := &recordingMathProvider{replies: []string{rawReply, "Confirmed."}}

	root := t.TempDir()
	st, err := store.Open(context.Background(), filepath.Join(root, "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	sess := runtime.New(st, llm.NewRunner(prov), root, "fake-model", permissions.ModeAuto, io.Discard)
	be := &recBackend{ev: make(chan ui.Event, 64)}
	var as *appState
	w := &stateCapture{
		appWidget: appWidget{ctx: context.Background(), sess: sess, themeName: "aurora"},
		state:     &as,
	}
	uiApp := ui.NewApp(w, ui.WithDynamicPrimaryScreen(), ui.WithTheme(uiTheme(theme.Active().Palette)))
	runner := ui.NewRunner(uiApp, be, nil)
	now := time.Now()
	runner.Start(now)
	_ = runner.HandleFrame(now)

	as.submit("explain the normalizer")
	waitFor(t, be, runner, now, func() bool {
		return strings.Contains(be.recorded(), "λ_CU") && !as.busy()
	})

	rec := stripSGR(be.recorded())
	if !strings.Contains(rec, "λ_CU") || !strings.Contains(rec, "O(n²)") || !strings.Contains(rec, "E = mc²") {
		t.Fatalf("scrollback did not render math:\n%s", rec)
	}

	// 1. Session.LastText() and persisted transcript/sessionlog MUST preserve raw LaTeX.
	if sess.LastText() != rawReply {
		t.Fatalf("LastText mutated: got %q, want %q", sess.LastText(), rawReply)
	}
	sessID := sess.SessionID()
	sess.EndChat(context.Background())

	msgBytes, err := os.ReadFile(filepath.Join(statedir.For(root), "sessions", sessID, "messages.json"))
	if err != nil {
		t.Fatalf("read messages.json: %v", err)
	}
	if !strings.Contains(string(msgBytes), `\\lambda_{\\text{CU}}`) || strings.Contains(string(msgBytes), "λ_CU") {
		t.Fatalf("messages.json did not preserve unmodified raw LaTeX:\n%s", msgBytes)
	}
	trBytes, err := os.ReadFile(filepath.Join(statedir.For(root), "sessions", sessID, "transcript.md"))
	if err != nil {
		t.Fatalf("read transcript.md: %v", err)
	}
	if !strings.Contains(string(trBytes), `$\lambda_{\text{CU}}$`) || strings.Contains(string(trBytes), "λ_CU") {
		t.Fatalf("transcript.md did not preserve unmodified raw LaTeX:\n%s", trBytes)
	}

	// 2. Resuming the session starts cleanly without replaying history into scrollback,
	// while sending the unmodified raw Markdown in provider context on the next turn.
	sess2 := runtime.New(st, llm.NewRunner(prov), root, "fake-model", permissions.ModeAuto, io.Discard)
	sess2.SetResume(sessID)
	be2 := &recBackend{ev: make(chan ui.Event, 64)}
	var as2 *appState
	w2 := &stateCapture{
		appWidget: appWidget{ctx: context.Background(), sess: sess2, themeName: "aurora"},
		state:     &as2,
	}
	uiApp2 := ui.NewApp(w2, ui.WithDynamicPrimaryScreen(), ui.WithTheme(uiTheme(theme.Active().Palette)))
	runner2 := ui.NewRunner(uiApp2, be2, nil)
	runner2.Start(now)
	_ = runner2.HandleFrame(now)
	be2.drain()

	startupOut := stripSGR(be2.recorded())
	if strings.Contains(startupOut, "λ_CU") || strings.Contains(startupOut, "explain the normalizer") {
		t.Fatalf("resumed session should start blank without rendering prior history, got:\n%s", startupOut)
	}

	as2.submit("follow up")
	waitFor(t, be2, runner2, now, func() bool {
		return strings.Contains(be2.recorded(), "Confirmed.") && !as2.busy()
	})
	sess2.EndChat(context.Background())

	prov.mu.Lock()
	defer prov.mu.Unlock()
	if len(prov.requests) < 2 {
		t.Fatalf("expected 2 provider calls, got %d", len(prov.requests))
	}
	foundRawInContext := false
	for _, req := range prov.requests[1:] {
		for _, m := range req.Messages {
			if m.Role == "assistant" {
				for _, b := range m.Blocks {
					if b.Text == rawReply {
						foundRawInContext = true
					}
				}
			}
		}
	}
	if !foundRawInContext {
		t.Fatalf("second turn wire.Request did not carry unmodified raw Markdown in assistant history: %+v", prov.requests[1].Messages)
	}
}
