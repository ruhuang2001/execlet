# Future directions

The current source covers lifecycle, execution, E2B background handles,
capability checks, opt-in aggregate policy, conservative restart recovery,
[local persistent volumes](operations.md#persistent-volumes), metrics, a
repeatable warm-image latency/fault suite, and an
[offline Playwright example](../mintlify/guides/playwright.md). SDK distributions
are built and installed in CI; registry publication still requires owner setup
and an explicit release. See [operations](operations.md) and [versioning](versioning.md).
The capabilities below are **not implemented**, not committed delivery plans.

| Capability | Next design step | Main cost or risk |
|---|---|---|
| Process checkpoints | [Capture and restore a consistent process and filesystem checkpoint](checkpoint-and-failover.md#process-memory-checkpoints) | Runtime compatibility and consistency at checkpoint time |
| Secret injection | Short-lived, narrowly scoped credentials; redaction in logs and server-side audit | Leakage through logs, environment variables, or untrusted code |
| Multi-tenancy and billing | Tenant-scoped scheduling, quotas, metering, and explicit resource termination | Noisy neighbours, authorization, billing correctness |
| Additional SDK languages beyond Go, Python, and TypeScript | Generate plain requests from the stable OpenAPI core, then implement and verify retries, replay, errors and cancellation per language | Semantic drift between clients |
| Kubernetes or microVM backend | Implement the existing `daemon.Backend` interface and verify lifecycle and execution semantics against the new runtime | Pause, OOM, eviction, and network semantics differ |
| Cross-host failover | [Transfer exclusive execution ownership to a second host](checkpoint-and-failover.md#cross-host-failover) | Source fencing, portable storage and multi-host reconciliation |
| Sustained-load benchmarks | Extend cold image, local image, template and prewarm measurements to concurrent long-running workloads | Hardware-dependent results, journal fsync cost, tail latency and cleanup saturation |
| Large or remote output archives | Extend bounded local output recovery to quota-backed remote storage and paged retrieval | Preserve cursor and truncation semantics across storage tiers |

The entry gate for any capability is an end-to-end scenario that exposes both its value and its failure mode. Matching method names do not prove that two runtime backends behave alike; a pause in particular must state whether it preserves memory, files, or both.
