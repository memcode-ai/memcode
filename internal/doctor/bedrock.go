package doctor

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/memcode-ai/memcode/internal/bedrock"
	"github.com/memcode-ai/memcode/internal/provider"
)

// bedrockChecks reports each attached Bedrock connection: credentials (with
// the renewal command when they fail), root-user use, the cached discovery,
// access states that need the user, and missing pricing. Read-only: no
// inference, no AWS configuration changes.
func bedrockChecks(ctx context.Context) []Result {
	conns, err := bedrock.Active()
	if err != nil {
		return []Result{{"bedrock", Fail, err.Error()}}
	}
	var out []Result
	for _, c := range conns {
		name := "bedrock " + c.Name
		mgr := provider.BedrockManager(c)
		cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		s, err := mgr.Reopen(cctx)
		cancel()
		if err != nil {
			var ce *bedrock.CredentialError
			if errors.As(err, &ce) {
				out = append(out, Result{name, Fail, fmt.Sprintf("credentials %s (%s, profile %s) — %s", ce.Kind, ce.Method, c.ProfileLabel(), ce.Hint)})
			} else {
				out = append(out, Result{name, Fail, err.Error()})
			}
			continue
		}
		detail := fmt.Sprintf("%s · %s · %s", c.ProfileLabel(), s.Region, s.Method)
		if s.Identity.Account != "" {
			detail += " · account " + s.Identity.Account
		}
		st := OK
		if s.Identity.Root() {
			st, detail = Warn, detail+" · signed in as the account ROOT user — use a least-privilege IAM identity for inference"
		}
		out = append(out, Result{name, st, detail})

		cat := mgr.Catalog()
		if cat == nil {
			out = append(out, Result{name + " models", Warn, "not discovered yet — run `memcode bedrock refresh`"})
			continue
		}
		counts := map[bedrock.AccessState]int{}
		for _, m := range cat.Models {
			counts[mgr.Access(m.ID).State]++
		}
		mst, md := OK, fmt.Sprintf("%d discovered, %d verified working (refreshed %s)", len(cat.Models), counts[bedrock.StateVerified], cat.FetchedAt.Local().Format("Jan 2 15:04"))
		if n := counts[bedrock.StateAgreementRequired] + counts[bedrock.StateZeroQuota] + counts[bedrock.StateRestricted]; n > 0 {
			mst = Warn
			md += fmt.Sprintf("; %d need action (%d agreement required, %d zero quota, %d restricted) — `memcode bedrock models`",
				n, counts[bedrock.StateAgreementRequired], counts[bedrock.StateZeroQuota], counts[bedrock.StateRestricted])
		}
		if len(cat.Warnings) > 0 {
			mst, md = Warn, md+"; last discovery warnings: "+cat.Warnings[0]
		}
		if time.Since(cat.FetchedAt) > 7*24*time.Hour {
			mst, md = Warn, md+"; discovery is over a week old — `memcode bedrock refresh`"
		}
		out = append(out, Result{name + " models", mst, md})
		if mgr.Prices() == nil {
			out = append(out, Result{name + " pricing", Warn, "AWS Price List not loaded — usage is reported as tokens only until `memcode bedrock refresh`"})
		}
	}
	return out
}
