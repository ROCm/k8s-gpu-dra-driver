# CI/CD Workflows

This repository uses five GitHub Actions workflows that together handle continuous integration, ROCm tarball builds, pre-release image builds, and production releases. All workflows delegate their heavy lifting to reusable workflows in [ROCm/common-infra-operator](https://github.com/ROCm/common-infra-operator).

## Workflows

### CI (`ci.yaml`)

**Trigger:** Pull requests targeting `main` or `release-v*` branches.

Runs two jobs in parallel:

| Job | What it does |
|-----|-------------|
| **Lint** | Runs `make check` which executes `golangci-lint`, `ineffassign`, and format checks. |
| **Test** | Runs `make test` to execute the Go test suite. |

### Image (`image.yaml`)

**Trigger:** Pushes to `main` or `release-v*` branches, and pull requests with the `ci-run` label.

Uses a concurrency group per branch to serialize builds and prevent tag race conditions.

| Job | When it runs | What it does |
|-----|-------------|-------------|
| **Auto Tag** | Push events only | Computes and pushes an auto-incrementing git tag. On `main` this produces `main-N` tags. On `release-v*` branches this produces `vX.Y.Z-N` build tags. |
| **Build & Push** | Push events (after Auto Tag) | Builds the container image and pushes it to `docker.io/amdpsdo/k8s-gpu-dra-driver:<tag>`. |
| **PR Build** | PRs labeled `ci-run` | Builds the container image tagged `pr-<number>` **without pushing** — validates that the image builds successfully. |

### ROCm Build (`rocm-build.yml`)

**Trigger:** Nightly cron (07:00 UTC), pull requests touching build infrastructure, and manual `workflow_dispatch`.

Builds the driver image and Helm chart against the latest ROCm nightly tarball. Mirrors the equivalent pipelines in [device-metrics-exporter](https://github.com/ROCm/device-metrics-exporter) and [device-config-manager](https://github.com/ROCm/device-config-manager).

| Job | What it does |
|-----|-------------|
| **Quartz nightly check** | Scheduled runs only. Gates the build on ROCm nightly readiness; everything downstream is skipped if the tarball isn't available. |
| **Read version** | Sources `env.sh` for `PROJECT_VERSION` and `ROCM_TARBALL_URL`. |
| **Resolve** | Shared `rocm-resolve.yml`: picks the newest nightly tarball from the CDN, derives the image tag, S3 prefix and suffix, and short-circuits on a dedup cache hit. |
| **Build DRA** / **Build Helm Chart** | Reusable `_build-dra.yml` / `_build-helm.yml`. Fetch the tarball, build, and upload artifacts. |
| **Publish** | Shared `rocm-publish.yml`. Skipped on pull requests. Uploads to `s3://<bucket>/k8s-gpu-dra-driver/nightly/<date>/` and pushes the images below. |

Images go to `docker.io/amdpsdo/k8s-gpu-dra-driver:<version>-<suffix>` and `docker.io/rocm/k8s-gpu-dra-driver:nightly-<date>`.

### ROCm Pre-Release Build (`rocm-prerelease-build.yml`)

**Trigger:** Daily cron (08:41 UTC) for the watch job, and manual `workflow_dispatch` with `dra_version` and `rocm_version`.

Builds against a ROCm release candidate or GA tarball. A `rocm_version` ending in `rcN` resolves to `rc.repo.amd.com`; a bare `X.Y.Z` resolves to `stable.repo.amd.com`.

For DRA v1.0.1 the watch job is pinned to ROCm `10.2.0` stable rather than tracking RCs.

| Job | What it does |
|-----|-------------|
| **Watch** | Scheduled runs only, on `main`. Finds the newest `release-vX.Y.Z` branch, reads `PROJECT_VERSION` and `ROCM_TARBALL_URL` from that branch's `env.sh`, derives the ROCm release line from the pinned tarball name, then dispatches this workflow for the newest `rcN` on that line. Exits quietly when no RC has been published yet. |
| **Require release branch** | Dispatch runs only. Rejects any ref that isn't `release-vX.Y.Z`. |
| **Resolve** → **Build** → **Publish** | As above, but artifacts land at `k8s-gpu-dra-driver/pre-release/<dra_version>-<rocm_version>-<N>/` with a sequential build number `N`. |

### Release (`release.yaml`)

**Trigger:** Pushed tags matching clean semver format `vX.Y.Z` (e.g. `v1.0.0`). Build tags like `v1.0.0-3` are excluded.

Runs three jobs:

| Job | What it does |
|-----|-------------|
| **Release Image** | Builds and pushes the container image to `docker.io/rocm/k8s-gpu-dra-driver:<version>` (the production registry). |
| **Publish Helm Chart** | Packages the Helm chart from `helm-charts-k8s/`, then commits it to the `gh-pages` branch to update the Helm repository at `https://rocm.github.io/k8s-gpu-dra-driver`. |
| **Draft Release** | Waits for the image and Helm chart to publish, then creates a draft GitHub Release with auto-generated release notes and the packaged Helm chart `.tgz` attached as an asset. |

## Lifecycle Summary

```
PR opened/updated
  └─► CI: lint + test
  └─► Image (if labeled "ci-run"): build without push
  └─► ROCm Build (if build infra touched): build without publish

Merge to main
  └─► Image: auto-tag (main-N) → build & push to amdpsdo

Merge to release-v*
  └─► Image: auto-tag (vX.Y.Z-N) → build & push to amdpsdo

Nightly (07:00 UTC)
  └─► ROCm Build: latest ROCm nightly → S3 + amdpsdo

Daily (08:41 UTC)
  └─► ROCm Pre-Release Watch: picks the ROCm version for the release branch
        └─► ROCm Pre-Release Build: → S3 + amdpsdo

Push tag vX.Y.Z
  └─► Release: build & push to rocm → publish Helm chart → draft GitHub release
```