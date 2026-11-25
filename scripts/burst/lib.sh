#!/usr/bin/env bash
# MM126 shared helpers for the burst image scripts. Sourced, never executed.
# Kept to bash 3.2-compatible syntax so --dry-run also works on a Mac.
# shellcheck disable=SC2034  # constants are used by the sourcing scripts

MM_REGION="${MM_REGION:-us-west-2}"
MM_BUCKET="${MM_BUCKET:-media-manipulator}"
# Resource ids from RUNBOOK 4.19 (MM123). None of them is a secret.
MM_SUBNETS="${MM_SUBNETS:-subnet-09c4144b464a3413e,subnet-0a5cdaee4febb78d9,subnet-0ffa06d407397f990,subnet-0d76e4ea060032607}"
MM_SG="${MM_SG:-sg-005b8dbe0db36040e}"
MM_PROFILE="${MM_PROFILE:-mm-burst-worker}"
# The base image every build starts from, PINNED. Until 2026-11-24 builds took
# whatever AWS's SSM parameter called "latest". On 2026-11-20 AWS published a new
# Deep Learning Base image (driver 620) without /usr/local/cuda-12.8/bin/nvcc,
# and the restore build died compiling RVRT's CUDA extension. ami-0e5b7b1a57b07ca51
# (20261106, driver 595, CUDA 12.8 toolkit, deprecated by AWS on 2028-11-06) is
# the base of the image, audio and video AMIs and of every build that passed.
# Moving to a newer base is a deliberate step: build-image.sh --base-ami latest.
MM_BASE_AMI="${MM_BASE_AMI:-ami-0e5b7b1a57b07ca51}"
MM_SSM_PARAM="${MM_SSM_PARAM:-/aws/service/deeplearning/ami/x86_64/base-oss-nvidia-driver-gpu-ubuntu-24.04/latest/ami-id}"
MM_FAMILIES="image audio video restore"
# MM139: families that are installed FRESH on the builder (not copied from the
# host). They have no host export, no host manifest and no drift comparison;
# their runtime manifest is computed on the builder from a recorded version
# manifest (repo commit + weight revision + pip freeze hash per model).
MM_FRESH_FAMILIES="lab-voice"
# The ffmpeg 8 packages (the host's NVENC build). mirror-ffmpeg.sh keeps a signed
# copy of the PPA in S3 so a build does not need Launchpad; the PPA is the fallback.
MM_FFMPEG_PPA_URL="${MM_FFMPEG_PPA_URL:-https://ppa.launchpadcontent.net/ubuntuhandbook1/ffmpeg8/ubuntu}"
MM_FFMPEG_MIRROR_KEY="${MM_FFMPEG_MIRROR_KEY:-burst-images/apt/ffmpeg8-noble-amd64.tar}"
# ffmpeg_apt_line KEYRING URI [OPTION]: the apt source line for those packages,
# verified with the PPA's own key (keys/ppa-ubuntuhandbook1-ffmpeg8.asc). The
# builder and mirror-ffmpeg.sh's self-test use the same line.
ffmpeg_apt_line() { printf 'deb [arch=amd64 signed-by=%s%s] %s noble main\n' "$1" "${3:+ $3}" "$2"; }
# The CUDA toolkit of the torch cu128 build used by every venv (nvcc, cuobjdump).
CUDA_HOME_DIR="${CUDA_HOME_DIR:-/usr/local/cuda-12.8}"
# Both target architectures: Ada (L4, g6/g6e) and Blackwell (g7). 8.6 is added
# only if MM128 keeps a g5/A10G candidate.
CUDA_ARCHES="${CUDA_ARCHES:-8.9;12.0}"
# mmcv: the exact tag the host runs (pip list says 2.1.0; INSTALL_VIDEO_RESTORATION.md says 2.2.0 and is stale).
MMCV_TAG="${MMCV_TAG:-v2.1.0}"
MMCV_COMMIT="${MMCV_COMMIT:-57c4e25e06e2d4f8a9357c84bcd24089a284dc88}"
# wanted_archs: CUDA_ARCHES as the names cuobjdump prints (sm_89, sm_120), one per line.
wanted_archs() { printf '%s\n' "$CUDA_ARCHES" | tr ';' '\n' | sed -e 's/\.//' -e 's/^/sm_/'; }
# cuda_archs FILE: the distinct CUDA architectures (sm_89, sm_120, ...) compiled
# into FILE, one per line. Returns 3 when cuobjdump is not on this machine and
# 4 when cuobjdump cannot read the file (its message goes to stderr). On
# 2026-11-11 the old check sent cuobjdump's errors to /dev/null, so "the tool is
# missing or failed" and "the code is not there" produced the same message.
cuda_archs() {
  local tool="$CUDA_HOME_DIR/bin/cuobjdump" out
  [ -x "$tool" ] || tool="$(command -v cuobjdump 2>/dev/null || true)"
  if [ -z "$tool" ] || [ ! -x "$tool" ]; then return 3; fi
  out="$("$tool" --list-elf "$1" 2>&1)" || { printf '%s\n' "$out" | sed -n '1,3p' >&2; return 4; }
  printf '%s\n' "$out" | sed -n 's/.*\.\(sm_[0-9a-z]*\)\.cubin.*/\1/p' | sort -u
}

# mmcv_wheel_key TORCH_VERSION PYTHON_TAG: the S3 key (without .whl/.json) of the
# two-architecture mmcv build for that torch and python. build-mmcv-wheel.sh
# writes it, the restore builder reads it: a different torch gets a different key.
mmcv_wheel_key() {
  local t="$1"
  printf 'burst-images/wheels/mmcv-%s-torch%s-%s-%s' "${MMCV_TAG#v}" "${t//+/_}" "$2" "$(wanted_archs | tr '\n' '-' | sed 's/-$//')"
}
MM_ROOT="${MM_ROOT:-/opt/media-manipulator-ai}"
MM_HOME="${MM_HOME:-/opt/mm-burst-home}"

# Root volume size (GiB) a family's burst profile launches with
# (internal/burst/profiles.go). An AMI cannot be launched with a smaller root
# than its snapshot, so the builder never exceeds this. A Go test keeps the two in sync.
profile_root_gib() {
  case "$1" in
    image) echo 100 ;;
    audio) echo 100 ;;
    video) echo 100 ;;
    restore) echo 150 ;;
    lab-voice) echo 200 ;; # internal/lab LabModel.Profile RootGiB; a Go test keeps them equal
    *) return 1 ;;
  esac
}

# Rough builder wall-clock hours per family (provision + smoke + snapshot), for the cost estimate.
build_hours() {
  case "$1" in
    image) echo 1.0 ;;
    audio) echo 1.0 ;;
    video) echo 0.6 ;;
    restore) echo 2.5 ;;
    lab-voice) echo 2.0 ;; # estimated, not measured: installs + about 40 GB of weights + 5 model smoke runs
  esac
}

# On-demand USD/hour (design 5, third-party figures until MM128).
price_per_hour() {
  case "$1" in
    g6.xlarge) echo 0.80 ;;
    g7.2xlarge) echo 2.52 ;;
    *) echo 0 ;;
  esac
}

# controller_key_env ENV_FILE: export the burst controller's AWS key from the API
# .env for this process only. The values are never printed.
controller_key_env() {
  local f="$1" k s
  [ -r "$f" ] || die "cannot read $f (the API .env)"
  k="$(grep -E '^BURST_AWS_ACCESS_KEY_ID=' "$f" | tail -n 1 | cut -d= -f2- | sed -e 's/^"//' -e 's/"$//' || true)"
  s="$(grep -E '^BURST_AWS_SECRET_ACCESS_KEY=' "$f" | tail -n 1 | cut -d= -f2- | sed -e 's/^"//' -e 's/"$//' || true)"
  [ -n "$k" ] && [ -n "$s" ] || die "BURST_AWS_ACCESS_KEY_ID / BURST_AWS_SECRET_ACCESS_KEY are not set in $f"
  export AWS_ACCESS_KEY_ID="$k" AWS_SECRET_ACCESS_KEY="$s" AWS_DEFAULT_REGION="$MM_REGION"
  unset AWS_PROFILE AWS_SESSION_TOKEN
}

log() { printf '%s %s\n' "$(date -u +%H:%M:%S)" "$*" >&2; }
die() { printf 'ERROR: %s\n' "$*" >&2; exit 1; }

valid_family() {
  local f
  for f in $MM_FAMILIES $MM_FRESH_FAMILIES; do [ "$f" = "$1" ] && return 0; done
  return 1
}

# is_fresh_family NAME: true for a family installed fresh on the builder (MM139).
is_fresh_family() {
  local f
  for f in $MM_FRESH_FAMILIES; do [ "$f" = "$1" ] && return 0; done
  return 1
}

valid_date() { [[ "$1" =~ ^[0-9]{4}-[0-9]{2}-[0-9]{2}$ ]]; }

confirm() {
  # confirm "question"; honours ASSUME_YES=1
  [ "${ASSUME_YES:-0}" = "1" ] && return 0
  local a
  read -r -p "$1 [y/N] " a
  [ "$a" = "y" ] || [ "$a" = "Y" ]
}

human_bytes() {
  awk -v b="$1" 'BEGIN{ split("B KiB MiB GiB TiB", u, " "); i=1; while (b>=1024 && i<5) { b/=1024; i++ } printf "%.1f %s", b, u[i] }'
}

# fmt_duration SECONDS -> "3 h 12 min"
fmt_duration() {
  awk -v s="$1" 'BEGIN{ h=int(s/3600); m=int((s-h*3600)/60); if (h>0) printf "%d h %02d min", h, m; else printf "%d min", (m<1?1:m) }'
}
