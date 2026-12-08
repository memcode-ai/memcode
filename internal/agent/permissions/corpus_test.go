package permissions

import "testing"

// Real command shapes from recorded sessions (tools/permreport's baseline),
// with what the gate needs to know about each: its class and whether every
// effect is local (contained by the sandbox → Auto runs it with no judge).
func TestRecordedCommandCorpus(t *testing.T) {
	cases := []struct {
		cmd   string
		risk  Risk
		cat   bool
		local bool
	}{
		{`cd /repo/memcode && go test -race ./internal/agent/runtime/... && go test -race ./internal/vxui/... && go build ./...`, Medium, false, true},
		{`cd /repo && python3 - <<'EOF'
p='x.go'; s=open(p).read(); open(p,'w').write(s)
EOF`, Medium, false, true},
		{`/tmp/bench/ab.sh anth-old /tmp/bench/bin/memcode-cdabf72b sonnet 2; /tmp/bench/ab.sh anth-new /tmp/bench/bin/memcode-HEAD sonnet 2`, Medium, false, true},
		{`for n in 1 2; do /tmp/bench/xh.sh codex $n; /tmp/bench/xh.sh claude $n; done; echo xh done`, Medium, false, true},
		{`sleep 120; tail -5 /tmp/testhost.log; ls -la /tmp/testhost.log`, Safe, false, true},
		{`sqlite3 "$DB" ".tables" 2>&1 | head`, Safe, false, true},
		{`command -v brew npm node; npm view @openai/codex version 2>&1 | tail -1`, Safe, false, true},
		{`npm install -g @openai/codex@0.174.0 2>&1 | tail -3`, Medium, false, true},
		{`gofmt -w internal/vxui && test -z "$(gofmt -l .)" && go vet ./...`, Medium, false, true},
		{`git add internal/x.go && git commit -m "x" && git push origin main`, Medium, false, false},
		{`git push origin :refs/tags/v0.56.19 && git push origin v0.56.19`, Dangerous, true, false},
		{`gh run view 46635771471 --json status`, Safe, false, true},
		{`gcloud run deploy svc --image x`, Dangerous, false, false},
		{`curl -s -H "Authorization: Bearer $TOKEN" https://x/v1/models`, Dangerous, false, false}, // a secret rides the request
		{`curl -s https://api.github.com/repos/x/y/releases/latest | jq .tag_name`, Safe, false, true},
		{`gh pr merge 3 --squash`, Dangerous, false, false},
		{`gh api -X POST repos/x/y/issues -f title=t`, Dangerous, false, false},
		{`rm -rf /tmp/bench/wt-x`, Dangerous, true, true},
	}
	for _, c := range cases {
		v := Analyze(c.cmd)
		if v.Risk != c.risk || v.Catastrophic != c.cat || v.LocalOnly() != c.local {
			t.Errorf("%.80q = (%v, cat=%v, local=%v %v), want (%v, %v, %v)", c.cmd, v.Risk, v.Catastrophic, v.LocalOnly(), v.Caps, c.risk, c.cat, c.local)
		}
	}
}
