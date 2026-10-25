# Applied by zino-ci on obs-a; GitHub pull requests run validation only.
terraform {
  backend "http" {
    lock_method   = "POST"
    unlock_method = "DELETE"
  }

  required_providers {
    grafana = {
      source  = "grafana/grafana"
      version = "~> 4.35.0"
    }
  }
}

provider "grafana" {
  alias = "grafana"

  url  = var.grafana_url
  auth = var.grafana_auth
}

variable "grafana_url" {
  description = "Grafana instance URL"
  type        = string
}

variable "grafana_auth" {
  description = "Grafana API token or basic auth credentials"
  type        = string
  sensitive   = true
}

variable "prometheus_datasource_uid" {
  type    = string
  default = "prometheus"
}

variable "loki_datasource_uid" {
  type    = string
  default = "loki"
}

variable "email_to" {
  type    = string
  default = "emails@palvir.dev"
}

resource "grafana_folder" "zino_ci" {
  provider = grafana.grafana

  title = "zino-ci"
}

resource "grafana_dashboard" "zino_ci_overview" {
  provider = grafana.grafana

  # Grafana 13 accepts a full schema-v2 envelope through this resource.
  # Keep the address and root uid so the classic dashboard updates in place.
  folder = grafana_folder.zino_ci.id
  config_json = templatefile("${path.module}/dashboards/zino-ci-overview.json.tftpl", {
    prometheus_uid = var.prometheus_datasource_uid
    loki_uid       = var.loki_datasource_uid
  })
}

resource "grafana_contact_point" "zino_ci_email" {
  provider = grafana.grafana

  name = "zino-ci deployment email"

  email {
    addresses               = [var.email_to]
    single_email            = true
    disable_resolve_message = false
    subject                 = "zino-ci deployment alert"
    message                 = "{{ len .Alerts.Firing }} zino-ci deployment alert(s) firing."
  }
}

resource "grafana_rule_group" "zino_ci_service_levels" {
  provider = grafana.grafana

  name             = "zino-ci service levels"
  folder_uid       = grafana_folder.zino_ci.uid
  interval_seconds = 60

  rule {
    name      = "Failed deployment ratio above 5%"
    condition = "C"
    for       = "5m"

    data {
      ref_id         = "A"
      datasource_uid = var.prometheus_datasource_uid

      relative_time_range {
        from = 3600
        to   = 0
      }

      model = jsonencode({
        expr          = "(sum(rate(zino_ci_jobs_completed_total{status=\"failed\"}[1h])) or vector(0)) / clamp_min((sum(rate(zino_ci_jobs_completed_total{status=~\"failed|succeeded\"}[1h])) or vector(0)), 0.001)"
        instant       = true
        intervalMs    = 1000
        maxDataPoints = 43200
        refId         = "A"
      })
    }

    data {
      ref_id         = "C"
      datasource_uid = "__expr__"

      relative_time_range {
        from = 0
        to   = 0
      }

      model = jsonencode({
        conditions = [{
          evaluator = {
            params = [0.05]
            type   = "gt"
          }
          operator = {
            type = "and"
          }
          query = {
            params = ["A"]
          }
          reducer = {
            params = []
            type   = "last"
          }
          type = "query"
        }]
        datasource = {
          type = "__expr__"
          uid  = "__expr__"
        }
        expression    = "A"
        intervalMs    = 1000
        maxDataPoints = 43200
        refId         = "C"
        type          = "threshold"
      })
    }

    no_data_state  = "OK"
    exec_err_state = "Error"

    annotations = {
      summary     = "zino-ci failed deployment ratio is above 5% over the last hour."
      description = "Investigate recent failed jobs and target step output in the zino-ci dashboard."
    }

    labels = {
      service = "zino-ci"
      slo     = "deployment_success"
    }

    notification_settings {
      contact_point   = "telegram"
      group_by        = ["alertname", "service"]
      group_wait      = "30s"
      group_interval  = "5m"
      repeat_interval = "4h"
    }
  }

  # Loki-based: Prometheus increase() misses the first failure on a newborn
  # counter series (counter appears already at 1, then stays flat).
  rule {
    name      = "Any failed deployment in 15 minutes"
    condition = "C"
    for       = "1m"

    data {
      ref_id         = "A"
      datasource_uid = var.loki_datasource_uid
      # Preserve the existing Grafana instant-query setting during CI cutover.
      query_type = "instant"

      relative_time_range {
        from = 900
        to   = 0
      }

      model = jsonencode({
        expr          = "sum(count_over_time({service_name=\"zino-ci\"} |= \"deployment_job_failed\" [15m]))"
        queryType     = "instant"
        intervalMs    = 1000
        maxDataPoints = 43200
        refId         = "A"
      })
    }

    data {
      ref_id         = "C"
      datasource_uid = "__expr__"

      relative_time_range {
        from = 0
        to   = 0
      }

      model = jsonencode({
        conditions = [{
          evaluator = {
            params = [0]
            type   = "gt"
          }
          operator = {
            type = "and"
          }
          query = {
            params = ["A"]
          }
          reducer = {
            params = []
            type   = "last"
          }
          type = "query"
        }]
        datasource = {
          type = "__expr__"
          uid  = "__expr__"
        }
        expression    = "A"
        intervalMs    = 1000
        maxDataPoints = 43200
        refId         = "C"
        type          = "threshold"
      })
    }

    no_data_state  = "OK"
    exec_err_state = "Error"

    annotations = {
      summary     = "zino-ci recorded at least one failed deployment in the last 15 minutes."
      description = "Open the zino-ci dashboard and inspect the failed job step output."
    }

    labels = {
      service = "zino-ci"
      slo     = "deployment_failure"
    }

    notification_settings {
      contact_point   = "telegram"
      group_by        = ["alertname", "service"]
      group_wait      = "30s"
      group_interval  = "5m"
      repeat_interval = "4h"
    }
  }
}
