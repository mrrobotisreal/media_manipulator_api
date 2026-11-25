# Burst worker images (MM126)

The GPU burst workers (`docs/design/GPU_BURST_EC2.md`, RUNBOOK 4.19) run the same commands as the host, at the same absolute paths. Each worker family is one AMI built from a copy of the host's own runtime, so a remote run is the same argv as a local one.

| Family | Tools | Host paths (see `internal/burst/manifest/families/<family>.paths`) | Raw size |
|---|---|---|---|
| `image` | rembg, Real-ESRGAN, EasyOCR redact, LaMa | venvs `bg-remove`, `vision-privacy`, `inpaint`; `bin/realesrgan-ncnn-vulkan`; `models/rembg`, `models/yunet`; the three env scripts; Vulkan ICD; 3 scripts; `~/.EasyOCR/model`, `big-lama.pt` | 17 GB |
| `audio` | DeepFilterNet, Demucs, faster-whisper | venvs `audio-clean`, `audio-separate`; `/opt/creatv/whisper-ct2`; HF cache for faster-whisper `medium` and `large-v3`; DeepFilterNet3 checkpoint; Demucs `htdemucs` weights | 19 GB |
| `video` | RIFE | `bin/rife-ncnn-vulkan` (all models, 0.45 GB); `frame_interpolate_rife.py` | 0.5 GB |
| `restore` | Real-ESRGAN, SwinIR, HAT, BasicVSR++, RVRT, VRT, GFPGAN, CodeFormer, FBCNN, SCUNet, NAFNet | venvs `restore-sr`, `restore-vsr-mm`, `face-restore`, `preclean`; `repos/{CodeFormer,FBCNN,HAT,NAFNet,RVRT,SCUNet,SwinIR,VRT}`; `models/restore` (3.2 GB); 4 scripts | 35 GB |

`ollama` and `voices` are MM130/MM131. The generative experiments (`gen-diffbir`, `gen-supir`, `repos/DiffBIR`), `document-ocr`, `paddleocr-vl`, `photo` and `voices` venvs are not in any family.

## When to rebuild

After **any** change to a path named in a family's `.paths` list: a pip upgrade in one of its venvs, a new model file, a changed wrapper script in `/opt/media-manipulator-ai/scripts`. `burst-ctl status` shows the family as `stale: true`, and the API logs `burst: image <family> is stale vs host (rebuild with scripts/burst/build-image.sh <family>)` once a day. A stale image still runs unless `BURST_REFUSE_STALE_IMAGES=true`. Also rebuild when the DLAMI has a security update you want. If you add a new path, add it to the family's `.paths` file first, run `go test ./internal/burst/...` (the exclusion test), and rebuild.

## What runs where

Everything below runs **on the server** (`ssh mwintrow@100.74.11.69`) in `~/media-manipulator/api`. Nothing runs on the MacBook.

1. **Export** (`scripts/burst/export-runtime.sh <family> --date YYYY-MM-DD`). Run inside `tmux`. Read-only on every source. Builds `burst-ctl`, prints the paths, the size and the upload time at several upstream speeds, asks `y/N`, then `tar | zstd -3` to `/var/tmp/mm-burst-export/` and uploads to `s3://media-manipulator/burst-images/<date>/<family>.tar.zst` plus `<family>.manifest.json` with the controller key read from `.env` (never printed). The local files are deleted at the end. Use `--dry-run` to see the plan only.
2. **Build** (`scripts/burst/build-image.sh <family> <date> [--instance-type g7.2xlarge]`). Needs the `mm-burst-builder` AWS profile (`~/.aws/credentials`), not the controller key. It starts from the **pinned** base image `MM_BASE_AMI` in `scripts/burst/lib.sh` (`ami-0e5b7b1a57b07ca51`, Deep Learning Base OSS Nvidia Driver GPU AMI (Ubuntu 24.04) 20261106, driver 595, CUDA 12.8 toolkit; see "Base image" below) and only reports when AWS has published a newer one; `--base-ami latest` or `--base-ami ami-...` overrides it. prints a cost estimate, asks `y/N`, uploads a small bundle (these scripts + a `burst-ctl` build) to `s3://media-manipulator/burst/build/<date>/`, launches one on-demand g6.xlarge builder (tags `mm-burst=1`, `mm-burst-build=<family>`, terminate on shutdown, `shutdown -h +180`), and polls the status files the builder writes under `burst/build/<date>/`. On an all-pass smoke result it creates the AMI (`--no-reboot`; the builder cleaned itself first), tags the AMI and its snapshots, terminates the builder (always, also on failure) and prints `BURST_AMIS entry: <family>:x86_64=ami-...`.
3. **Prune** (`KEEP_AMIS="ami-a,ami-b" scripts/burst/prune-images.sh [--keep 2] [--yes]`). Dry run by default; keeps the newest 2 per family and anything in `KEEP_AMIS`.

The builder writes its status and smoke JSON under `burst/build/<date>/` because the `mm-burst-worker` role it runs as may write only under `burst/`. The 1-day lifecycle rule on `burst/` removes them; `build-image.sh` reads them immediately.

## What the builder does (`provision-<family>.sh`, as root on the builder)

1. apt: ImageMagick 6 (`convert`/`identify`, never `magick`), exiftool, vulkan-tools, jq, zstd, AWS CLI v2 if missing.
2. ffmpeg 8.1.x, the NVENC build of `ppa:ubuntuhandbook1/ffmpeg8` (the host's own source; the build checks the version and `h264_nvenc`). It is installed from the signed copy in `s3://media-manipulator/burst-images/apt/ffmpeg8-noble-amd64.tar` when that exists (see "The ffmpeg package copy" below), else from the PPA. Either way apt verifies it with the PPA's public key committed in `scripts/burst/keys/`; `add-apt-repository` is never used. tailscale from `pkgs.tailscale.com`; `tailscale up` is left to each run's user-data.
3. Downloads the tarball, verifies the sha256, unpacks to `/` with `--numeric-owner`, then checks `burst-ctl manifest <family> --from-dest` equals the exported runtime manifest (so a bad copy fails before anything else).
4. Vulkan: if `libEGL_nvidia.so.0` is missing it installs `libnvidia-gl-<driver major>-server`, and copies the system ICD's `api_version` into `/opt/media-manipulator-ai/vulkan/nvidia_icd_egl.json` (the path is hard-coded in Go; `library_path` stays `libEGL_nvidia.so.0`).
5. `restore` only: installs the **mmcv v2.1.0** wheel (commit `57c4e25e06e2d4f8a9357c84bcd24089a284dc88`, the version the host runs; `INSTALL_VIDEO_RESTORATION.md` still says v2.2.0) that `scripts/burst/build-mmcv-wheel.sh` built on the server for `TORCH_CUDA_ARCH_LIST="8.9;12.0"` and checked there with `cuobjdump` (see "The mmcv wheel" below). The builder checks the wheel's sha256 and commit, installs it offline, imports `mmcv.ops`, and lists the architectures again when `cuobjdump` is on the image. Nothing is compiled for mmcv on the builder. Then it pre-builds RVRT's torch JIT extension `deform_attn` for both architectures (installing `ninja-build` if no ninja is on PATH) and proves both from the build's own `build.ninja`. BasicVSR++ needs no `repos/mmagic` and no config file: `restore_video.py` builds the network from its class and loads the weights strictly (2026-11-12).
6. Installs `burst-worker.service` (HOME `/opt/mm-burst-home`, `HF_HUB_OFFLINE=1`, `TORCH_CUDA_ARCH_LIST="8.9;12.0"`, `CUDA_HOME=/usr/local/cuda-12.8`; not enabled), writes `/etc/mm-burst/image.json`.
7. Runs `smoke/<family>.sh` (below), uploads the JSON.
8. Cleans: `cloud-init clean --logs`, truncated machine id, removed ssh host keys, shell history, Tailscale state, `/tmp`, `/opt/media-manipulator-ai/tmp/*`.

### HOME model caches
Three tools keep models in the operator's home on the host (`~/.EasyOCR/model`, `~/.cache/torch/hub/checkpoints/{big-lama.pt,955717e8-8726e21a.th}`, `~/.cache/DeepFilterNet/DeepFilterNet3`). The export takes **only those files** and `tar --transform`s them to `/opt/mm-burst-home/...`; the worker unit sets `HOME=/opt/mm-burst-home`. Nothing else under `/home` is ever read (a test enforces it).

## Smoke tests (`scripts/burst/smoke/<family>.sh`)

Each runs the workload's real command (the same argv as the Go code) on a committed tiny fixture in `smoke/fixtures/` (256 px PNG, 3 s WAV, 2 s 360p MP4, a 32-frame 64 px PNG set), with the card pinned. Each case asserts exit 0, a valid output (`identify`/`ffprobe`/`grep`), and that `nvidia-smi` showed at least 40 MiB more GPU memory in use while it ran (a silent CPU fallback fails). `image` also asserts onnxruntime lists `CUDAExecutionProvider`. The JSON records seconds per case: MM128's first data points.
Run one on the host for comparison: `SMOKE_CARD=1 SMOKE_OUT=/tmp/s.json scripts/burst/smoke/image.sh` (it uses the GPU for a few seconds; do it when idle).

Deviations from the ticket's list, from the S0 inventory: the host has no faster-whisper `small` (only `medium`, the API default, and `large-v3`), so the audio test uses `medium`; the face-restore cases use a face-less fixture and assert the script's own `No faces were detected` error (the model still loads on the GPU); `basicvsrpp` runs 4 frames, `rvrt` and `vrt` run 32 (their temporal windows).

## Base image (pinned since 2026-11-24)

Every build starts from `MM_BASE_AMI` in `scripts/burst/lib.sh`: `ami-0e5b7b1a57b07ca51` (20261106, driver 595, `/usr/local/cuda-12.8`), the base of the image, audio and video AMIs. Until 2026-11-24 the script took whatever AWS's SSM parameter called "latest". AWS published a new base on 2026-11-20 (driver 620) without `/usr/local/cuda-12.8/bin/nvcc`, and a restore build died compiling RVRT's CUDA extension after the 34 GB unpack.

- The build prints a `Note:` when AWS has a newer base, and does not use it.
- Moving on is a deliberate step: `build-image.sh <family> <date> --base-ami latest` (or an id), check every family's smoke result, then change `MM_BASE_AMI`. A family that compiles CUDA code (restore) sets `MM_NEEDS_NVCC=1`, and its `preflight` step stops in the first minutes when the base has no CUDA 12.8 compiler.
- AWS marks `ami-0e5b7b1a57b07ca51` deprecated on 2028-11-06; it can still be launched by id after that.

## The ffmpeg package copy (`scripts/burst/mirror-ffmpeg.sh`)

Every worker image installs ffmpeg from a Launchpad PPA. On 2026-11-11 Launchpad and Ubuntu's key server were unreachable for hours and a restore builder waited 170 minutes for them (about $7). Since then:

- **A copy in our bucket.** `scripts/burst/mirror-ffmpeg.sh` (on the server, normal user, free, about a minute) downloads the PPA's signed index, checks its signature with the committed key (fingerprint `F4E48910A020E77056748B745738AE8480447DDF`, the one Launchpad reports for the PPA), checks every package list and all 36 packages against it by sha256, proves apt accepts the result, and uploads one 34 MiB tar to `burst-images/apt/` with the controller key from `.env`. The builder unpacks it and uses it as a local apt source; apt checks the PPA's signature again there, so nothing in S3 is trusted by itself. The image keeps neither the copy nor a source entry for it.
- **When to run it again:** only when you want builds to pick up a newer ffmpeg from the PPA. It refuses anything that is not 8.1.x.
- **Without the copy** a build still works as long as Launchpad answers, and now fails within minutes with a clear message when it does not.
- **Time limits.** Every download in provisioning runs under `net SECONDS` (or `apt_get`, or curl's own limits); a test (`TestProvisionDownloadsAllHaveATimeLimit`) refuses a new one without. A timeout is written to the status as `TIMED OUT after Ns: <command>`.
- **A quiet builder is a stuck builder.** `build-image.sh` terminates the builder and stops when its status has not changed for 90 minutes (`MM_STALL_SECONDS`). Smoke runs report after each case, so they never look quiet.

## The mmcv wheel (`scripts/burst/build-mmcv-wheel.sh`)

The host's mmcv is compiled for its own cards only (sm_120). A worker may be an L4 (sm_89), so the `restore` image needs both. Until 2026-11-11 the builder compiled that itself: 40 minutes of rented GPU time, after which a check failed with `mmcv _ext has no sm_89 code`. That check sent `cuobjdump`'s own errors to `/dev/null`, so a missing or failing tool and missing code produced the same message; the same compiler flags were later shown on the server to produce both architectures. Now:

- **Built once on the server** (normal user, free, 10 to 20 minutes at the lowest CPU priority, no machine launched): `scripts/burst/build-mmcv-wheel.sh`. It only reads the `restore-vsr-mm` venv (python, torch headers, setuptools) and works under `/var/tmp/mm-mmcv-wheel`; it never installs into the venv. It checks the pinned commit, compiles, lists the architectures inside the wheel with `cuobjdump` (both must be there, or nothing is uploaded), and uploads the wheel plus a record (sha256, commit, torch, python) to `burst-images/wheels/`.
- **The key holds the torch and python version** (`mmcv-2.1.0-torch2.11.0_cu128-cp312-sm_89-sm_120`). After a torch upgrade in that venv, `build-image.sh restore` stops before launching anything and names this script.
- **Run it again** after a torch or python change in the `restore-vsr-mm` venv, or a change of `MMCV_TAG`. `--rebuild` forces a new compile; otherwise a finished build of the same commit is reused.

## When a build fails

`build-image.sh` ends a failed build with a box: `BUILD FAILED`, then `REASON: <the builder's own FAILED line>`. A failed check reads `FAILED: <what was checked>`. An error in the scripts themselves (an unset variable, a failing command) reads `FAILED: the build script itself stopped ... Its last message: <line>`; that is a bug to fix in `scripts/burst/`, not a problem with the image. Every status line the builder wrote is shown once, in order.

## Troubleshooting

- **`no export for '<family>'`**: run the export first, with the same `--date`.
- **Driver mismatch / `no kernel image is available`**: the DLAMI's driver must be at least what the cu128 wheels need (the host runs 590.48.01; the DLAMI ships 595.x). A `no kernel image` error in `restore` means the mmcv step did not run for both architectures; check `$MM_PROVISION_LOG` in the failure log.
- **Vulkan ICD** (`vkCreateInstance` failed, `realesrgan`/`rife` smoke fail): the builder log shows the `libnvidia-gl` step. Check `ldconfig -p | grep libEGL_nvidia` on a builder and `/opt/media-manipulator-ai/vulkan/nvidia_icd_egl.json`.
- **mmcv build failure**: `nvcc` must be CUDA 12.8 (`/usr/local/cuda-12.8`). If the DLAMI dropped 12.8, set `CUDA_HOME_DIR` in `provision-common.sh` and keep it equal to the torch wheel's CUDA minor version.
- **Root device**: the DLAMI uses `/dev/sda1`, the default. Set `BURST_ROOT_DEVICE` only if a build result box says to.
- **Root disk larger than the profile root**: the build refuses; raise `RootGiB` in `internal/burst/profiles.go` and in `scripts/burst/lib.sh` (a test keeps the two equal).
- **A builder left running**: it terminates itself after 3 h; the API reaper spares `mm-burst-build` instances for 4 h and terminates older ones. Console: EC2 → Instances → tag `mm-burst-build`.
- **Stale after a rebuild**: the AMI id in `BURST_AMIS` is still the old one; update `.env` and restart the API.

## Cost

A build is about $0.50 (video) to $2 (restore) of g6.xlarge time. Snapshot storage is about $0.05 per GB-month on used blocks (an upper bound is the provisioned root size: 100 + 100 + 100 + 150 GiB = $22.50 a month). Prune keeps the newest two per family.

## Open decisions logged by MM126

- One AMI per family serves both Ada (L4) and Blackwell. The G7 smoke run of `restore` decides whether a second AMI is needed.
- `INSTALL_VIDEO_RESTORATION.md` says mmcv v2.2.0; the host runs 2.1.0 and the image rebuilds 2.1.0.
- Whisper `small` and `large-v3-turbo` (`/opt/creatv/models`, owned by `syncd`) are not in the audio family.

## Before the first build: the API on the server must run MM126 or later

The API's burst reaper terminates any `mm-burst=1` instance that is not a live run. From MM126 on, it spares image builders (tag `mm-burst-build`) for 4 hours. An API older than MM126 kills a builder about a minute after launch. That happened on 2026-11-10. So deploy the API (and restart it) after pulling MM126, **before** running `build-image.sh`. `build-image.sh` also stops at once with the reason if its builder disappears, instead of waiting out its timeout.
