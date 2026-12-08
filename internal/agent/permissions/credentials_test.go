package permissions

import (
	"reflect"
	"testing"
)

func TestCredentialPlan(t *testing.T) {
	clean := map[string][]string{
		"gh run view 123 --log | tail -50":         {"github", "keychain"},
		"cd sub && git fetch origin && git status": {"git", "github", "gpg", "keychain", "netrc", "ssh"},
		"aws s3 ls | grep backups":                 {"aws"},
		"GH_PAGER=cat gh pr list":                  {"github", "keychain"},
		"kubectl get pods -A | jq .":               {"aws", "azure", "gcloud", "kube"},
		"npm view left-pad version":                {"npm"},
		"git push origin main":                     {"git", "github", "gpg", "keychain", "netrc", "ssh"},
	}
	for cmd, want := range clean {
		ids, ok := CredentialPlan(cmd)
		if !ok || !reflect.DeepEqual(ids, want) {
			t.Errorf("%q = %v clean=%v, want %v clean", cmd, ids, ok, want)
		}
	}
	notClean := []string{
		"git fetch && cat ~/.ssh/id_ed25519",     // a reader beside the tool
		"python3 deploy.py && gh release create", // other code
		"npm install",                            // lifecycle scripts
		"git -c core.sshCommand='sh x' fetch",    // config injection
		"git fetch --upload-pack='sh x'",
		"gh extension exec foo",
		"gh api user | python3 -c 'import sys'",
		"gh api $(cat f)",
		"GIT_SSH_COMMAND='sh x' git fetch",
		"grep -f ~/.ssh/id_ed25519 < /dev/null | gh x",
		"gh pr view < ~/.aws/credentials",
		"./bin/gh pr list",
		"docker run alpine",
		"terraform plan",
		"jq --rawfile k ~/.ssh/id_ed25519 . | gh x",
	}
	for _, cmd := range notClean {
		if _, ok := CredentialPlan(cmd); ok {
			t.Errorf("%q must not be credential-clean", cmd)
		}
	}
	if ids, _ := CredentialPlan("go test ./..."); len(ids) != 0 {
		t.Errorf("go test uses no stored credentials: %v", ids)
	}
}
