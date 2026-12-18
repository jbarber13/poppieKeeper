---
title: Infrastructure
description: GCP setup, deployment, CI/CD pipeline
sidebar:
  order: 5
---

## Overview

### Where it runs

The system runs on Google Cloud Platform (GCP). All infrastructure is defined as code, so it can be reproduced or audited at any time.

### How it deploys

When developers push code changes, container images are built and published automatically. For production releases, images are promoted from dev to prod without rebuilding -- guaranteeing dev and prod run identical code.

### Security posture

Secrets (API keys, RPC endpoints) are stored in a managed secrets service -- never in code. The signing key lives in a hardware security module (HSM) and cannot be extracted. Each service has its own limited permissions (principle of least privilege).

---

## Technical Details

### Compute

The push [keeper](/keeper/) and monitor run as [Cloud Run](https://cloud.google.com/run) **Jobs**, not Services. They don't serve HTTP traffic -- Cloud Scheduler triggers them directly on a cron cadence. Jobs spin up, do their work, and exit. This avoids paying for idle containers and eliminates the need for an HTTP server in the keeper binary.

The alert relay is the exception: it runs as a Cloud Run **Service** because it needs to receive webhook notifications from GCP Monitoring. It enriches those alerts with context from Cloud Logging before forwarding them to the [alerting](/alerting/) platform.

### Key management

The keeper's Ethereum signing key lives in a Cloud KMS HSM (hardware security module) at the `HSM` protection level. The key material never leaves the hardware -- signing requests go to the HSM, and only the signature comes back. This is critical for an oracle keeper: even if the application or its runtime environment were fully compromised, the attacker could not extract the private key. They could request signatures while they have access, but they cannot take the key with them. The keeper address is derived from the HSM public key.

### Secrets

API keys, RPC URLs, and webhook endpoints are stored in [Secret Manager](https://cloud.google.com/secret-manager). The Cloud Run jobs and services load them at startup via IAM-bound access -- secrets are never baked into container images or checked into source. Each workload has its own service account with access only to the secrets it needs.

### Storage

Operational state is stored in [GCS](https://cloud.google.com/storage) as simple JSON files -- not a database. This includes the halt latch (whether the keeper is paused), the run lock (distributed mutex to prevent concurrent pushes), and the event cursor (last-processed block for the monitor). Files use TTLs for automatic expiry where appropriate. The pattern works because all state is small, infrequently updated, and doesn't need transactional guarantees.



