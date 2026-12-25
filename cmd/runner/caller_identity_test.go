package main

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

func readRepoFile(t *testing.T, path ...string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(append([]string{"..", ".."}, path...)...))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// runWorkflows is every workflow file a call of run.yml reaches, by name.
func runWorkflows(t *testing.T) map[string]string {
	t.Helper()
	local := regexp.MustCompile(`(?m)^ +uses: \./\.github/workflows/(\S+)`)
	files := map[string]string{}
	for queue := []string{"run.yml"}; len(queue) > 0; queue = queue[1:] {
		if _, seen := files[queue[0]]; seen {
			continue
		}
		files[queue[0]] = readRepoFile(t, ".github", "workflows", queue[0])
		for _, m := range local.FindAllStringSubmatch(files[queue[0]], -1) {
			queue = append(queue, m[1])
		}
	}
	return files
}

// callableWorkflows is every workflow file a calling repository's jobs come from, by name.
func callableWorkflows(t *testing.T) map[string]string {
	t.Helper()
	files := runWorkflows(t)
	for _, file := range reviewWorkflows {
		files[file] = readRepoFile(t, ".github", "workflows", file)
	}
	return files
}

// signingWorkflows is the callable files that sign in to Google Cloud.
func signingWorkflows(t *testing.T) []string {
	t.Helper()
	var signing []string
	for file, yml := range callableWorkflows(t) {
		if strings.Contains(yml, "service_account: ${{") {
			signing = append(signing, file)
		}
	}
	slices.Sort(signing)
	return signing
}

// A file missing here fails a caller's job at sign-in; one too many lets a
// caller choose the inputs of a workflow it has no reason to run.
func TestACallerRepositoryIsAdmittedToTheCallableFilesThatSignInAndNoOther(t *testing.T) {
	tf := readRepoFile(t, "infra", "identity.tf")
	list := regexp.MustCompile(`(?m)^ +caller_workflows += toset\(\[(.*)\]\)$`).FindStringSubmatch(tf)
	if list == nil {
		t.Fatal("identity.tf has no one-line caller_workflows set")
	}
	var got []string
	for _, m := range regexp.MustCompile(`"([^"]+)"`).FindAllStringSubmatch(list[1], -1) {
		got = append(got, m[1])
	}
	slices.Sort(got)
	if want := signingWorkflows(t); !slices.Equal(got, want) {
		t.Errorf("caller_workflows is %v, but a caller's jobs sign in from %v", got, want)
	}
}

// Leaving the variable out must fail the plan while a caller is admitted, and
// its value must stay out of a plan's output.
func TestAnApplyWithoutTheCallerIdsCannotRemoveACaller(t *testing.T) {
	_, variable, _ := strings.Cut(readRepoFile(t, "infra", "variables.tf"), "variable \"caller_repository_ids\" {\n")
	variable, _, _ = strings.Cut(variable, "\n}\n")
	tf := readRepoFile(t, "infra", "identity.tf")
	_, guard, _ := strings.Cut(tf, "resource \"terraform_data\" \"callers_admitted\" {\n")
	guard, _, _ = strings.Cut(guard, "\n}\n")
	_, provider, _ := strings.Cut(tf, "resource \"google_iam_workload_identity_pool_provider\" \"github\" {\n")
	provider, _, _ = strings.Cut(provider, "\n}\n")
	for _, c := range []struct{ name, block, want string }{
		{"caller_repository_ids", variable, `(?m)^  default +=\s+null$`},
		{"caller_repository_ids", variable, `(?m)^  sensitive +=\s+true$`},
		{"callers_admitted", guard, `(?m)^  count = local\.has_callers \? 1 : 0$`},
		{"callers_admitted", guard, `(?m)^    prevent_destroy = nonsensitive\(var\.caller_repository_ids == null\)$`},
		{"the github provider", provider, `(?m)^  depends_on = \[terraform_data\.callers_admitted\]$`},
	} {
		if !regexp.MustCompile(c.want).MatchString(c.block) {
			t.Errorf("%s lacks %s", c.name, c.want)
		}
	}
}

// The condition is the only thing that keeps a caller to its files, its main and
// this owner, so each part is pinned as written, whitespace apart.
func TestTheGitHubProviderAdmitsACallerOnlyByFileOwnerAndMain(t *testing.T) {
	flat := func(name string) string {
		return strings.Join(strings.Fields(readRepoFile(t, "infra", name)), " ")
	}
	identity, variables := flat("identity.tf"), flat("variables.tf")
	for _, c := range []struct{ name, src, want string }{
		{"workflow_ref", identity, `workflow_ref = "${var.github_repository}/.github/workflows/%s@refs/heads/main"`},
		{"own_repository", identity, `own_repository = "assertion.repository_id == \"${var.github_repository_id}\""`},
		{"caller_run", identity, `caller_run = "assertion.repository_id in ${jsonencode(sort(local.caller_ids))} && assertion.job_workflow_ref in ${jsonencode([for f in sort(local.caller_workflows) : format(local.workflow_ref, f)])}"`},
		{"admitted_repositories", identity, `admitted_repositories = [local.own_repository, "(${local.own_repository} || (${local.caller_run}))"][local.has_callers ? 1 : 0]`},
		{"the github provider's condition", identity, `attribute_condition = "${local.admitted_repositories} && assertion.repository_owner_id == \"${var.github_owner_id}\" && assertion.ref == \"refs/heads/main\""`},
		{"the caller_repository_ids validation", variables, `condition = var.caller_repository_ids == null ? true : !contains(var.caller_repository_ids, var.rule_stack_repository_id) && !contains(var.caller_repository_ids, var.github_repository_id)`},
	} {
		if !strings.Contains(c.src, c.want) {
			t.Errorf("%s is no longer %s", c.name, c.want)
		}
	}
}
