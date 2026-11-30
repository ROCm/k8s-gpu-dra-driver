# Copyright (c) Advanced Micro Devices, Inc. All rights reserved.
#
# Licensed under the Apache License, Version 2.0 (the \"License\");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an \"AS IS\" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.
#
# Project-level environment defaults for k8s-gpu-dra-driver
# Override any of these by exporting them in your shell before running scripts.

# Basic driver identity
: ${DRIVER_NAME:=k8s-gpu-dra-driver}
: ${MODULE:=github.com/ROCm/${DRIVER_NAME}}

# Versioning / metadata
# PROJECT_VERSION is the build version, matching the other ROCm operator repos.
# It defaults the image tag (DRIVER_IMAGE_TAG), the image version label, the
# binaries' main.version, and the Helm chart version/appVersion (CHART_VERSION).
# Override per build: make PROJECT_VERSION=vX.Y.Z build helm
# Keep it at the latest released version; bump it when a release is cut.
: ${PROJECT_VERSION:=v1.0.1}
: ${VENDOR:=amd.com}
: ${APIS:=gpu/v1alpha1}

# Toolchain
: ${GOLANG_VERSION:=1.27.3}
: ${BUILDIMAGE_TAG:=v1.1}

# AMD SMI (theRock) — prebuilt libamd_smi is vendored under third_party/amd_smi.
# Refresh with `make rocm-tarball-fetch` after bumping this URL (see scripts/update-amdsmi.sh).
: ${ROCM_TARBALL_URL:=https://stable.repo.amd.com/rocm/core/tarball/therock-dist-linux-multiarch-10.2.0.tar.gz}

# Container/image defaults
: ${DRIVER_IMAGE_REGISTRY:=docker.io/rocm}
: ${DRIVER_IMAGE_NAME:="${DRIVER_NAME}"}
: ${DRIVER_IMAGE_PLATFORM:=ubi-minimal-9.6}
: ${DRIVER_IMAGE_TAG:="${PROJECT_VERSION}"}

# Helm/chart defaults
: ${DRIVER_CHART_REGISTRY:=docker.io/rocm}

# Kind defaults
: ${KIND_K8S_REPO:=https://github.com/kubernetes/kubernetes.git}
: ${KIND_K8S_TAG:=v1.36.0}
: ${BUILD_KIND_IMAGE:=false}
: ${KIND_CLUSTER_NAME:=${DRIVER_NAME}-cluster}

# Defaults for Makefile/CI gates (these can be overridden externally)
: ${HELM:="go run helm.sh/helm/v3/cmd/helm@latest"}
