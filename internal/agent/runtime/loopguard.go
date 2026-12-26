package runtime

import (
	"github.com/memcode-ai/memcode/engine/wire"
	"github.com/memcode-ai/memcode/internal/agent/tools"
)

// changedState reports whether a batch successfully changed the workspace:
// an edit or patch whose result is not an error.
func changedState(uses, results []wire.Block) bool {
	ok := map[string]bool{}
	for _, r := range results {
		if !r.IsError {
			ok[r.ToolUseID] = true
		}
	}
	for _, u := range uses {
		if (u.Name == tools.EditFile || u.Name == tools.ApplyPatch) && ok[u.ID] {
			return true
		}
	}
	return false
}
