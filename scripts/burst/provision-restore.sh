#!/usr/bin/env bash
# MM126: provision the 'restore' worker image on a builder instance.
# Venvs restore-sr, restore-vsr-mm, face-restore, preclean. Installs the two-architecture mmcv wheel built on the server and pre-builds the RVRT JIT extension.
#   provision-restore.sh [--dry-run] [--smoke-only] [--date YYYY-MM-DD]
set -euo pipefail
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
MM_FAMILY=restore
# Compiles RVRT's CUDA extension on the builder: needs the CUDA 12.8 nvcc (step_preflight).
MM_NEEDS_NVCC=1
# shellcheck source=provision-common.sh
. "$HERE/provision-common.sh"
parse_provision_args "$@"
restore_rebuild() { step_rebuild_mmcv; step_prebuild_rvrt_ext; }
provision_main restore_rebuild
