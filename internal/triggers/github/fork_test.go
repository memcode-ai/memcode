package github

import "testing"

// A workflow run for another repository's branch (a fork's pull request) is
// authored by someone without access here and never becomes a task.
func TestForkWorkflowRunIsIgnored(t *testing.T) {
	const run = `{"action":"completed","repository":{"full_name":"o/r"},"sender":{"login":"someone"},"workflow_run":{"name":"CI","conclusion":"failure","head_branch":"main"`
	for name, head := range map[string]string{
		"fork":    `,"event":"pull_request","head_repository":{"full_name":"someone/r"}}}`,
		"missing": `}}`,
		"null":    `,"head_repository":null}}`,
	} {
		if task, ok := taskFromEvent("workflow_run", []byte(run+head)); ok {
			t.Errorf("%s: became a task: %q", name, task)
		}
	}
	if _, ok := taskFromEvent("workflow_run", []byte(run+`,"head_repository":{"full_name":"O/R"}}}`)); !ok {
		t.Error("a same-repository failure must still become a task")
	}
}
