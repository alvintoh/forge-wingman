variable "project_id" {
  type    = string
  default = "forge-wingman"
}

variable "region" {
  type    = string
  default = "us-central1"
}

# Numeric ids, not names: a deleted-and-recreated name cannot inherit them.
variable "github_repository_id" {
  type    = string
  default = "1382834276"
}

# The rule stack the projections are generated from.
variable "rule_stack_repository_id" {
  type    = string
  default = "1282955517"
}

variable "github_owner_id" {
  type    = string
  default = "24959836"
}

# Workload Identity bindings match on job_workflow_ref, which names the repository;
# the provider's condition still pins the numeric ids above.
variable "github_repository" {
  type    = string
  default = "alvintoh/forge-wingman"
}

# Numeric ids of other repositories of the same owner whose main may call run.yml and get
# the identities a run here gets. Never write one in a tracked file: sensitive keeps it out
# of a plan's output. Left out (null) means "unchanged" and fails the plan when a caller is
# admitted; [] means "none" and removes it (README, A second repository).
variable "caller_repository_ids" {
  type      = set(string)
  default   = null
  sensitive = true

  validation {
    condition     = var.caller_repository_ids == null ? true : alltrue([for id in var.caller_repository_ids : can(regex("^[1-9][0-9]*$", id))])
    error_message = "caller_repository_ids takes numeric repository ids, not names."
  }

  # The publisher's binding matches the rule stack's id across the whole pool, so that
  # repository keeps to its own provider.
  validation {
    condition     = var.caller_repository_ids == null ? true : !contains(var.caller_repository_ids, var.rule_stack_repository_id) && !contains(var.caller_repository_ids, var.github_repository_id)
    error_message = "caller_repository_ids must not name this repository or the rule stack."
  }
}

# The dispatcher's image; deploy-dispatcher.yml pushes it by digest and applies
# the job with it. Built from the Dockerfile with CMD=dispatcher.
variable "dispatcher_image" {
  type = string
}

# The webhook's image; built from the Dockerfile with CMD=webhook, pushed by hand
# and named by digest.
variable "webhook_image" {
  type = string
}

# The surface's image; deploy-surface.yml pushes it by digest and applies the
# service with it. Built from the Dockerfile with CMD=surface.
variable "surface_image" {
  type = string
}

# The one Google account IAP lets through to the surface.
variable "surface_owner_email" {
  type = string

  validation {
    condition     = can(regex("^[^@\\s]+@[^@\\s]+$", var.surface_owner_email))
    error_message = "surface_owner_email must be a Google account address, such as owner@example.com."
  }
}

# The Linear agent the job acts for, as Linear's own id for it. A poll refuses
# to admit anything if the token it reads is a different agent's.
variable "linear_delegate" {
  type = string
}

# Optional settings the dispatcher reads from its own environment, which the
# surface is given too so its Configuration page shows them; a key left out keeps
# its default. The allowed keys are the WINGMAN_ variables
# internal/dispatcher/settings.go and cmd/dispatcher/main.go read, and change
# with them. WINGMAN_REVIEW_WIP holds only until the owner saves a Review WIP
# in the owner database, which then governs admission.
variable "dispatcher_settings" {
  type    = map(string)
  default = {}

  validation {
    condition = alltrue([for k in keys(var.dispatcher_settings) : contains([
      "WINGMAN_PLATFORM_CAP", "WINGMAN_LARGE_CAP", "WINGMAN_REVIEW_WIP",
      "WINGMAN_STABLE_RUNS", "WINGMAN_RISE_WITHIN", "WINGMAN_HALVE_BEYOND",
      "WINGMAN_TWO_STAGE",
      "WINGMAN_DECISION_TIMEOUT", "WINGMAN_DECISIONS",
    ], k)])
    error_message = "dispatcher_settings may only set the WINGMAN_ limits and tuning the dispatcher reads."
  }
}

# The repository variable WINGMAN_FRONT_END_PATHS, given to the surface so it
# can seed and read each project's front-end change default.
variable "wingman_front_end_paths" {
  type    = string
  default = "{\"alvintoh/forge-wingman\":[\"web/\"]}"
}
