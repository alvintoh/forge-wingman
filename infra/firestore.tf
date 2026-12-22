# The one database forge-wingman's data moves into, replacing `(default)` and `owner`
# (adr/0019 is superseded by the single-database ADR). Same protection as the others.
resource "google_firestore_database" "forge_wingman" {
  name        = "forge-wingman"
  type        = "FIRESTORE_NATIVE"
  location_id = var.region

  # The same protection as the other databases: a destroy must fail, not delete it.
  delete_protection_state = "DELETE_PROTECTION_ENABLED"
  deletion_policy         = "PREVENT"

  depends_on = [google_project_service.this]

  lifecycle {
    prevent_destroy = true
  }
}

# The queue's claim read, ordered by the Linear priority the dispatcher wrote and
# then by when the run was queued, which a single-field index cannot serve.
resource "google_firestore_index" "queue_claim_by_queued_at_forge_wingman" {
  project    = var.project_id
  database   = google_firestore_database.forge_wingman.name
  collection = "runs"

  fields {
    field_path = "state"
    order      = "ASCENDING"
  }

  fields {
    field_path = "linear_priority"
    order      = "ASCENDING"
  }

  fields {
    field_path = "queued_at"
    order      = "ASCENDING"
  }
}

# Serves the latest-settled-runs query behind concurrency tuning.
resource "google_firestore_index" "settled_by_size_and_concurrency_forge_wingman" {
  project    = var.project_id
  database   = google_firestore_database.forge_wingman.name
  collection = "runs"

  fields {
    field_path = "size"
    order      = "ASCENDING"
  }

  fields {
    field_path = "outcome"
    order      = "ASCENDING"
  }

  fields {
    field_path = "claim_concurrency"
    order      = "ASCENDING"
  }

  fields {
    field_path = "settled_at"
    order      = "DESCENDING"
  }
}

# Serves the size estimate's scan: the latest settled runs of one size, which an
# equality on size alone cannot order.
resource "google_firestore_index" "settled_runs_of_size_forge_wingman" {
  project    = var.project_id
  database   = google_firestore_database.forge_wingman.name
  collection = "runs"

  fields {
    field_path = "size"
    order      = "ASCENDING"
  }

  fields {
    field_path = "settled_at"
    order      = "DESCENDING"
  }
}

# Serves a project's last activity: the newest run row of one repository.
resource "google_firestore_index" "runs_by_repo_and_updated_at_forge_wingman" {
  project    = var.project_id
  database   = google_firestore_database.forge_wingman.name
  collection = "runs"

  fields {
    field_path = "repo"
    order      = "ASCENDING"
  }

  fields {
    field_path = "updated_at"
    order      = "DESCENDING"
  }
}
