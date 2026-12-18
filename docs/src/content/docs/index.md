---
title: Poppie Oracle Keeper
description: Automated price oracle for Ondo Global Markets tokenized securities on BSC
template: splash
hero:
  title: Poppie Oracle Keeper
  tagline: Automated price feeds for Ondo GM tokenized securities on BSC
  actions:
    - text: Architecture
      link: /architecture/
      icon: right-arrow
---

## How it works

On a regular interval, the keeper fetches stock prices from Chainlink Data Streams, multiplies by Ondo's share conversion rate, validates against two safety guards (circuit breaker + cumulative deviation cap), signs with a hardware security key, and pushes to the oracle contract on BSC. A separate monitor checks system health and alerts to the alerting platform.

## Pages

| | |
|---|---|
| [Architecture](/architecture/) | System design, data flow, security model |
| [Smart Contracts](/contracts/) | Oracle design, safety mechanisms, events |
| [Keeper](/keeper/) | Push pipeline, monitor checks, halt latch |
| [Assets & Sessions](/assets-sessions/) | Supported assets, trading hours, Chainlink feed mapping |
| [Infrastructure](/infrastructure/) | GCP setup, CI/CD, deployment |
| [Alerting](/alerting/) | Alert policies, alert relay, incident response |
| [FAQ](/faq/) | Common questions about the system |

## Addresses (BSC Production)

| Role | Address |
|---|---|
| Oracle | [`0xAE83F1A1Ea8a4e7CbcaC3551B88E22Baea25f26D`](https://bscscan.com/address/0xAE83F1A1Ea8a4e7CbcaC3551B88E22Baea25f26D) |
| Adapter | [`0x92dad5eEE3245c2aD9766225Ff15beDf650646ea`](https://bscscan.com/address/0x92dad5eEE3245c2aD9766225Ff15beDf650646ea) |
| Keeper (KMS HSM) | [`0xEA2b72Ed98470Dd7403E2F3da375aD2a77b1c00A`](https://bscscan.com/address/0xEA2b72Ed98470Dd7403E2F3da375aD2a77b1c00A) |
