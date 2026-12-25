resource "google_service_account" "runner" {
  account_id   = "runner"
  display_name = "Forge Wingman runner"

  depends_on = [google_project_service.this]
}

# The identity model.yml runs under: it reads projections and creates completions,
# and holds nothing on Firestore.
resource "google_service_account" "model" {
  account_id   = "wingman-model"
  display_name = "Forge Wingman model"

  depends_on = [google_project_service.this]
}

# The identity the rule stack's publish workflow runs under: it creates projections and
# moves projections/current, and holds nothing else.
resource "google_service_account" "publisher" {
  account_id   = "wingman-publisher"
  display_name = "Forge Wingman projection publisher"

  depends_on = [google_project_service.this]
}

# The identity pr-review.yml's context job runs under: it reads the Linear app's client
# credentials to mint a read token, and holds nothing else.
resource "google_service_account" "pr_review" {
  account_id   = "wingman-pr-review"
  display_name = "Forge Wingman PR review"

  depends_on = [google_project_service.this]
}

# The identity plans-refresh.yml runs under: it reads the plans, the settled runs and the
# vendors' public pages and writes each plan's dated facts, and holds nothing else.
resource "google_service_account" "plans_refresh" {
  account_id   = "wingman-plans-refresh"
  display_name = "Forge Wingman plans refresh"

  depends_on = [google_project_service.this]
}

locals {
  # A job's token names the workflow file its steps come from; for a job outside a
  # reusable workflow that is checked by the README's rollout step 1, not assumed.
  workflow_ref       = "${var.github_repository}/.github/workflows/%s@refs/heads/main"
  workflow_principal = "principalSet://iam.googleapis.com/${google_iam_workload_identity_pool.github.name}/attribute.job_workflow_ref/${local.workflow_ref}"
  runner_workflows   = toset(["run.yml", "infra-smoke.yml"])
  model_workflows    = toset(["model.yml", "model-smoke.yml", "fix-round.yml", "rebase-repair.yml"])

  # The files a caller repository gets an identity from: run.yml, the files it calls that
  # sign in, and pr-review.yml. The bindings match on the file alone, whoever calls it, so
  # the provider's condition is what keeps a caller out of every other bound file.
  caller_workflows = toset(["run.yml", "model.yml", "fix-round.yml", "rebase-repair.yml", "pr-review.yml"])

  caller_ids  = var.caller_repository_ids == null ? toset([]) : var.caller_repository_ids
  has_callers = nonsensitive(length(local.caller_ids) > 0)

  own_repository = "assertion.repository_id == \"${var.github_repository_id}\""
  caller_run     = "assertion.repository_id in ${jsonencode(sort(local.caller_ids))} && assertion.job_workflow_ref in ${jsonencode([for f in sort(local.caller_workflows) : format(local.workflow_ref, f)])}"

  # Indexed, not a conditional: a conditional marks both results sensitive, which would
  # hide the condition from a plan that has no caller to hide.
  admitted_repositories = [local.own_repository, "(${local.own_repository} || (${local.caller_run}))"][local.has_callers ? 1 : 0]
}

# In the state only while a caller repository is admitted. It stops an apply that leaves
# caller_repository_ids out from quietly removing that access: the plan would destroy it,
# and fails. Passing the variable as [] says the removal is meant.
resource "terraform_data" "callers_admitted" {
  count = local.has_callers ? 1 : 0

  lifecycle {
    prevent_destroy = nonsensitive(var.caller_repository_ids == null)
  }
}

resource "google_iam_workload_identity_pool" "github" {
  workload_identity_pool_id = "github"
  display_name              = "GitHub Actions"

  depends_on = [google_project_service.this]
}

resource "google_iam_workload_identity_pool_provider" "github" {
  workload_identity_pool_id          = google_iam_workload_identity_pool.github.workload_identity_pool_id
  workload_identity_pool_provider_id = "github"
  display_name                       = "GitHub OIDC"

  attribute_mapping = {
    "google.subject"                = "assertion.sub"
    "attribute.repository_id"       = "assertion.repository_id"
    "attribute.repository_owner_id" = "assertion.repository_owner_id"
    "attribute.job_workflow_ref"    = "assertion.job_workflow_ref"
  }

  # Without a condition any repository on GitHub could mint a token against this pool; main-only keeps a
  # branch that rewrites a workflow from getting one. ref is the caller's own branch, and the
  # branch in job_workflow_ref is the one this repository's file was taken from.
  attribute_condition = "${local.admitted_repositories} && assertion.repository_owner_id == \"${var.github_owner_id}\" && assertion.ref == \"refs/heads/main\""

  oidc {
    issuer_uri = "https://token.actions.githubusercontent.com"
  }

  # Puts the guard in a plan targeted at this provider too.
  depends_on = [terraform_data.callers_admitted]
}

# The rule stack's own provider, so the one above never admits it.
resource "google_iam_workload_identity_pool_provider" "rule_stack" {
  workload_identity_pool_id          = google_iam_workload_identity_pool.github.workload_identity_pool_id
  workload_identity_pool_provider_id = "rule-stack"
  display_name                       = "GitHub OIDC (rule stack)"

  # No job_workflow_ref: bindings are pool-wide, so mapping it would let a rule-stack token match a workflow binding.
  attribute_mapping = {
    "google.subject"                = "assertion.sub"
    "attribute.repository_id"       = "assertion.repository_id"
    "attribute.repository_owner_id" = "assertion.repository_owner_id"
  }

  attribute_condition = "assertion.repository_id == \"${var.rule_stack_repository_id}\" && assertion.repository_owner_id == \"${var.github_owner_id}\" && assertion.ref == \"refs/heads/main\" && (assertion.event_name == \"push\" || assertion.event_name == \"workflow_dispatch\")"

  oidc {
    issuer_uri = "https://token.actions.githubusercontent.com"
  }
}

resource "google_service_account_iam_member" "runner_wif_workflow" {
  for_each = local.runner_workflows

  service_account_id = google_service_account.runner.name
  role               = "roles/iam.workloadIdentityUser"
  member             = format(local.workflow_principal, each.value)
}

resource "google_service_account_iam_member" "model_wif" {
  for_each = local.model_workflows

  service_account_id = google_service_account.model.name
  role               = "roles/iam.workloadIdentityUser"
  member             = format(local.workflow_principal, each.value)
}

resource "google_service_account_iam_member" "pr_review_wif" {
  service_account_id = google_service_account.pr_review.name
  role               = "roles/iam.workloadIdentityUser"
  member             = format(local.workflow_principal, "pr-review.yml")
}

resource "google_service_account_iam_member" "plans_refresh_wif" {
  service_account_id = google_service_account.plans_refresh.name
  role               = "roles/iam.workloadIdentityUser"
  member             = format(local.workflow_principal, "plans-refresh.yml")
}

# The refresh writes only a plan's facts documents, but Firestore IAM scopes to databases,
# not subcollections, so it holds the same read/write the runner does and the command's
# store interface is what holds it to the facts. Like the runner's, it is limited to the app
# database.
resource "google_project_iam_member" "plans_refresh_datastore" {
  project = var.project_id
  role    = "roles/datastore.user"
  member  = google_service_account.plans_refresh.member

  condition {
    title       = "only-the-app-database"
    description = "Only the forge-wingman database; a database created later stays denied until a binding names it (adr/0026)"
    expression  = "resource.name == \"projects/${var.project_id}/databases/${google_firestore_database.forge_wingman.name}\""
  }

  # IAM grants add up: create the conditional binding before destroying the unconditional
  # one, or the identity has no datastore access while the apply runs.
  lifecycle {
    create_before_destroy = true
  }

  depends_on = [google_project_service.this]
}

# pr-review.yml's post job reads the owner's auto-merge settings once more before it
# requests a merge, so this identity can read documents, never write one. Like the runner's
# grant it is limited to the app database.
resource "google_project_iam_member" "pr_review_datastore" {
  project = var.project_id
  role    = "roles/datastore.viewer"
  member  = google_service_account.pr_review.member

  condition {
    title       = "only-the-app-database"
    description = "Only the forge-wingman database; a database created later stays denied until a binding names it (adr/0026)"
    expression  = "resource.name == \"projects/${var.project_id}/databases/${google_firestore_database.forge_wingman.name}\""
  }

  # IAM grants add up: create the conditional binding before destroying the unconditional
  # one, or the identity has no datastore access while the apply runs.
  lifecycle {
    create_before_destroy = true
  }

  depends_on = [google_project_service.this]
}

resource "google_project_iam_member" "runner_datastore" {
  project = var.project_id
  role    = "roles/datastore.user"
  member  = google_service_account.runner.member

  # `resource.type` is not pinned: its Firestore value is undocumented (README, Owner database).
  condition {
    title       = "only-the-app-database"
    description = "Only the forge-wingman database; a database created later stays denied until a binding names it (adr/0026)"
    expression  = "resource.name == \"projects/${var.project_id}/databases/${google_firestore_database.forge_wingman.name}\""
  }

  # IAM grants add up: create the conditional binding before destroying the unconditional
  # one, or the runner has no datastore access while a run starts mid-apply.
  lifecycle {
    create_before_destroy = true
  }

  depends_on = [google_project_service.this]
}

resource "google_storage_bucket_iam_member" "runner_completions" {
  bucket = google_storage_bucket.completions.name
  role   = "roles/storage.objectCreator"
  member = google_service_account.runner.member
}

resource "google_storage_bucket_iam_member" "runner_projections" {
  bucket = google_storage_bucket.projections.name
  role   = "roles/storage.objectViewer"
  member = google_service_account.runner.member
}

resource "google_storage_bucket_iam_member" "model_completions" {
  bucket = google_storage_bucket.completions.name
  role   = "roles/storage.objectCreator"
  member = google_service_account.model.member
}

resource "google_storage_bucket_iam_member" "model_projections" {
  bucket = google_storage_bucket.projections.name
  role   = "roles/storage.objectViewer"
  member = google_service_account.model.member
}

resource "google_service_account_iam_member" "publisher_wif" {
  service_account_id = google_service_account.publisher.name
  role               = "roles/iam.workloadIdentityUser"
  member             = "principalSet://iam.googleapis.com/${google_iam_workload_identity_pool.github.name}/attribute.repository_id/${var.rule_stack_repository_id}"
}

resource "google_storage_bucket_iam_member" "publisher_projections" {
  bucket = google_storage_bucket.projections.name
  role   = "roles/storage.objectCreator"
  member = google_service_account.publisher.member

  condition {
    title      = "projections-prefix-only"
    expression = "resource.name.startsWith(\"projects/_/buckets/${google_storage_bucket.projections.name}/objects/projections/\")"
  }
}

# Overwriting an object needs delete, so it is granted on the pointer alone: a published
# projections/<sha>/ object stays create-only.
resource "google_storage_bucket_iam_member" "publisher_current" {
  bucket = google_storage_bucket.projections.name
  role   = "roles/storage.objectUser"
  member = google_service_account.publisher.member

  condition {
    title      = "projections-current-only"
    expression = "resource.name == \"projects/_/buckets/${google_storage_bucket.projections.name}/objects/projections/current\""
  }
}

# The identity deploy-surface.yml runs under: it pushes the surface's image and
# applies the surface service alone, and holds no secret value, no Firestore grant
# and nothing on the dispatcher or the webhook.
resource "google_service_account" "surface_deploy" {
  account_id   = "wingman-surface-deploy"
  display_name = "Forge Wingman surface deploy"

  depends_on = [google_project_service.this]
}

resource "google_service_account_iam_member" "surface_deploy_wif" {
  service_account_id = google_service_account.surface_deploy.name
  role               = "roles/iam.workloadIdentityUser"
  member             = format(local.workflow_principal, "deploy-surface.yml")
}

resource "google_artifact_registry_repository_iam_member" "surface_deploy_push" {
  location   = google_artifact_registry_repository.images.location
  repository = google_artifact_registry_repository.images.name
  role       = "roles/artifactregistry.writer"
  member     = google_service_account.surface_deploy.member
}

resource "google_cloud_run_v2_service_iam_member" "surface_deploy_developer" {
  project  = var.project_id
  location = google_cloud_run_v2_service.surface.location
  name     = google_cloud_run_v2_service.surface.name
  role     = "roles/run.developer"
  member   = google_service_account.surface_deploy.member
}

# A revision runs as the surface's account, so deploying one acts as it.
resource "google_service_account_iam_member" "surface_deploy_act_as" {
  service_account_id = google_service_account.surface.name
  role               = "roles/iam.serviceAccountUser"
  member             = google_service_account.surface_deploy.member
}

# The state bucket is made by hand and named again in versions.tf's backend, which
# cannot read a variable; rename both together. The grant reaches the objects
# under infra/ and a listing of that prefix, which the backend makes to find its
# workspaces.
resource "google_storage_bucket_iam_member" "surface_deploy_state" {
  bucket = "forge-wingman-tfstate"
  role   = "roles/storage.objectUser"
  member = google_service_account.surface_deploy.member

  condition {
    title      = "infra-prefix-only"
    expression = "resource.name.startsWith(\"projects/_/buckets/forge-wingman-tfstate/objects/infra/\") || (resource.name == \"projects/_/buckets/forge-wingman-tfstate\" && api.getAttribute(\"storage.googleapis.com/objectListPrefix\", \"\").startsWith(\"infra/\"))"
  }
}

# What a plan targeted at the surface service refreshes besides the service: the
# project and its IAM policy (data.google_project.this, surface_datastore), the
# enabled APIs, and the operation a service update returns. A custom role, as no
# predefined one holds these reads without others.
resource "google_project_iam_custom_role" "surface_deploy_reader" {
  role_id = "surfaceDeployReader"
  title   = "Surface deploy reader"
  permissions = [
    "resourcemanager.projects.get",
    "datastore.databases.getMetadata",
    "resourcemanager.projects.getIamPolicy",
    "run.operations.get",
    "serviceusage.services.get",
    "serviceusage.services.list",
  ]
}

resource "google_project_iam_member" "surface_deploy_reader" {
  project = var.project_id
  role    = google_project_iam_custom_role.surface_deploy_reader.id
  member  = google_service_account.surface_deploy.member
}

# The merge token's metadata and policy, which the same plan refreshes; never its value.
resource "google_project_iam_custom_role" "surface_deploy_secret_reader" {
  role_id = "surfaceDeploySecretReader"
  title   = "Surface deploy secret metadata reader"
  permissions = [
    "secretmanager.secrets.get",
    "secretmanager.secrets.getIamPolicy",
  ]
}

resource "google_secret_manager_secret_iam_member" "surface_deploy_secret_reader" {
  secret_id = google_secret_manager_secret.surface_merge_token.id
  role      = google_project_iam_custom_role.surface_deploy_secret_reader.id
  member    = google_service_account.surface_deploy.member
}

# The identity deploy-dispatcher.yml runs under: it pushes the dispatcher's image
# and applies the dispatcher job alone, and holds no secret value, no Firestore
# grant and nothing on the surface or the webhook.
resource "google_service_account" "dispatcher_deploy" {
  account_id   = "wingman-dispatcher-deploy"
  display_name = "Forge Wingman dispatcher deploy"

  depends_on = [google_project_service.this]
}

resource "google_service_account_iam_member" "dispatcher_deploy_wif" {
  service_account_id = google_service_account.dispatcher_deploy.name
  role               = "roles/iam.workloadIdentityUser"
  member             = format(local.workflow_principal, "deploy-dispatcher.yml")
}

resource "google_artifact_registry_repository_iam_member" "dispatcher_deploy_push" {
  location   = google_artifact_registry_repository.images.location
  repository = google_artifact_registry_repository.images.name
  role       = "roles/artifactregistry.writer"
  member     = google_service_account.dispatcher_deploy.member
}

# Updating the job alone: get and update the job, and read the operation a job
# update returns, without run.jobs.run or execution control.
resource "google_project_iam_custom_role" "dispatcher_deploy_updater" {
  role_id = "dispatcherDeployUpdater"
  title   = "Dispatcher deploy updater"
  permissions = [
    "run.jobs.get",
    "run.jobs.update",
    "run.operations.get",
  ]
}

resource "google_cloud_run_v2_job_iam_member" "dispatcher_deploy_updater" {
  project  = var.project_id
  location = google_cloud_run_v2_job.dispatcher.location
  name     = google_cloud_run_v2_job.dispatcher.name
  role     = google_project_iam_custom_role.dispatcher_deploy_updater.id
  member   = google_service_account.dispatcher_deploy.member
}

# The job runs as the dispatcher's account, so deploying one acts as it.
resource "google_service_account_iam_member" "dispatcher_deploy_act_as" {
  service_account_id = google_service_account.dispatcher.name
  role               = "roles/iam.serviceAccountUser"
  member             = google_service_account.dispatcher_deploy.member
}

resource "google_storage_bucket_iam_member" "dispatcher_deploy_state" {
  bucket = "forge-wingman-tfstate"
  role   = "roles/storage.objectUser"
  member = google_service_account.dispatcher_deploy.member

  condition {
    title      = "infra-prefix-only"
    expression = "resource.name.startsWith(\"projects/_/buckets/forge-wingman-tfstate/objects/infra/\") || (resource.name == \"projects/_/buckets/forge-wingman-tfstate\" && api.getAttribute(\"storage.googleapis.com/objectListPrefix\", \"\").startsWith(\"infra/\"))"
  }
}

# What a plan targeted at the dispatcher job refreshes besides the job: the
# project and its IAM policy, the enabled APIs, and the operation a job update
# returns. A custom role, as no predefined one holds these reads without others.
resource "google_project_iam_custom_role" "dispatcher_deploy_reader" {
  role_id = "dispatcherDeployReader"
  title   = "Dispatcher deploy reader"
  permissions = [
    "datastore.databases.getMetadata",
    "resourcemanager.projects.get",
    "resourcemanager.projects.getIamPolicy",
    "run.operations.get",
    "serviceusage.services.get",
    "serviceusage.services.list",
  ]
}

resource "google_project_iam_member" "dispatcher_deploy_reader" {
  project = var.project_id
  role    = google_project_iam_custom_role.dispatcher_deploy_reader.id
  member  = google_service_account.dispatcher_deploy.member
}

# Every app secret's metadata and policy, never its value. A plan targeted at the
# job refreshes the whole google_secret_manager_secret.app resource through
# dispatcher_linear_app, so the grant covers all of its instances, not just the
# two the job reads.
resource "google_project_iam_custom_role" "dispatcher_deploy_secret_reader" {
  role_id = "dispatcherDeploySecretReader"
  title   = "Dispatcher deploy secret metadata reader"
  permissions = [
    "secretmanager.secrets.get",
    "secretmanager.secrets.getIamPolicy",
  ]
}

resource "google_secret_manager_secret_iam_member" "dispatcher_deploy_secret_reader" {
  for_each = local.app_secrets

  secret_id = google_secret_manager_secret.app[each.value].id
  role      = google_project_iam_custom_role.dispatcher_deploy_secret_reader.id
  member    = google_service_account.dispatcher_deploy.member
}
