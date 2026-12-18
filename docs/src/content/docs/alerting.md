---
title: Alerting
description: Alert architecture, alert categories, and incident response philosophy
sidebar:
  order: 6
---

## Overview

When something goes wrong, the team is notified within minutes on the alerting platform. Notifications include the actual error message, not just a generic alert name.

Alerts fall into two categories:

- **Operational** -- system health issues like job failures, application errors, or transaction reverts.
- **Security** -- unauthorized or unexpected changes to IAM policies, signing keys, or service deployments.

Most alerts auto-resolve once the underlying issue clears. No manual intervention is needed to dismiss them.

The exception is the safety shutoff. If the [halt latch](/keeper/#halt-latch) triggers, the system stops pushing prices entirely and a human must investigate before it resumes. This is deliberate -- the system errs on the side of stopping rather than risking pushing bad data.

---

## Technical Details

### Alerting architecture

The alerting pipeline flows through several stages:

1. The [keeper](/keeper/) and monitor emit **structured JSON logs** to stderr.
2. [GCP Cloud Logging](https://cloud.google.com/logging) ingests all logs.
3. **Log-based metrics** extract specific patterns from those logs (e.g., error severity, halt events, transaction reverts).
4. [GCP Monitoring](https://cloud.google.com/monitoring) alert policies evaluate conditions against these metrics. This includes both pattern-match checks (something happened) and **metric-absence checks** (something expected did not happen).
5. When a condition fires, GCP sends a webhook to the **alert relay** service.
6. The alert relay enriches the raw notification with actual log context and forwards it to the alerting platform.

### Alert categories

**Operational** alerts cover system health:

- **Job liveness** -- absence detection alerts if the keeper or monitor has not completed successfully within an expected window.
- **Application errors** -- any error-severity log from a push or monitor run.
- **Halt latch** -- the safety shutoff tripped after consecutive failures.
- **Transaction reverts** -- a submitted on-chain transaction reverted.

**Security** alerts cover unauthorized or unexpected changes:

- **IAM changes** -- modifications to IAM policies on the project or key management resources.
- **KMS key operations** -- creation or destruction of signing key versions.
- **Service account key creation** -- should never happen under normal operation (the system uses workload identity).
- **Unauthorized deployments** -- a new service revision deployed outside of a known deploy window.

### Alert relay

GCP Monitoring's built-in notifications are minimal -- they tell you an alert fired, but not what the actual error was. The alert relay solves this.

The relay ([`cmd/alert-relay`](https://github.com/oku-trade/poppie/tree/main/cmd/alert-relay)) is a Cloud Run Service that receives GCP webhook notifications, queries Cloud Logging for the log entries that caused the alert, and posts an enriched notification to the alerting platform with the alert summary and relevant log lines.

### Design decisions

**Log-based alerting** -- alerts are driven by structured log output rather than custom application metrics. This keeps the application simple (just log correctly) and avoids maintaining a separate metrics pipeline.

**Auto-close** -- alert policies are configured to auto-close incidents once the condition clears. Without this, GCP defaults to keeping incidents open for 7 days, which creates noise and makes it hard to distinguish active problems from resolved ones.

**Rate limiting** -- log-based alerts are rate-limited to avoid alert storms. If the same condition keeps firing, the team gets one notification per window rather than a flood.

### Incident response philosophy

The system is designed to **stop and alert** rather than continue operating in a degraded state. The halt latch is the key mechanism: after consecutive failures, it halts all price pushes and requires manual intervention to resume. This ensures a human reviews the situation before the system pushes potentially incorrect data on-chain.

