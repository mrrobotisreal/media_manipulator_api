package burst

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// On 2026-11-24 a restore build started from the base image AWS had just
// published (20261120, driver 620). That image has no CUDA 12.8 nvcc, and the
// build died compiling RVRT's extension after downloading 34 GB. Every earlier
// build had run on 20261106 because it happened to be "latest" then. The base
// is now pinned, a newer one is only reported, and a family that compiles CUDA
// code checks for the compiler in its first minutes.

const pinnedBase = "ami-0e5b7b1a57b07ca51"

func baseFakeAWS() string {
	return `#!/bin/sh
echo "$*" >> "$MM_REC/aws.log"
case "$1 $2" in
  "ec2 run-instances") echo i-0builder; exit 0 ;;
  "ec2 describe-instances") printf 'terminated\tClient.UserInitiatedShutdown: User initiated shutdown\n'; exit 0 ;;
  "ec2 terminate-instances") exit 0 ;;
esac
case "$*" in
  *"s3api head-object"*) exit 0 ;;
  *"s3 cp s3://"*manifest.json*) echo '{"runtimeManifest":"abc123"}' ;;
  *"s3 cp "*|*"s3 rm "*) exit 0 ;;
  *"ssm get-parameter"*) echo ami-07949cf3c630141f0 ;;
  *"Images[0].Name"*) echo "Deep Learning Base OSS Nvidia Driver GPU AMI (Ubuntu 24.04)" ;;
  *"Images[0].RootDeviceName"*) echo /dev/sda1 ;;
  *"Ebs.VolumeSize"*) echo 75 ;;
  *"Images[0].Architecture"*) echo x86_64 ;;
  *) echo "UNEXPECTED: $*" >&2; exit 99 ;;
esac
`
}

func TestBuildImageStartsFromThePinnedBaseImage(t *testing.T) {
	for _, tool := range []string{"bash", "jq", "go"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip("no " + tool)
		}
	}
	for _, c := range []struct {
		name     string
		args     []string
		wantBase string
		want     []string
	}{
		{"default: the pinned base, a newer one only reported", nil, pinnedBase,
			[]string{"Note:          AWS has a newer base image (ami-07949cf3c630141f0). Not used"}},
		{"--base-ami latest: AWS's newest, labelled untested", []string{"--base-ami", "latest"}, "ami-07949cf3c630141f0",
			[]string{"NOT the pinned base; builds on it are untested"}},
		{"--base-ami with an id", []string{"--base-ami", "ami-0123456789abcdef0"}, "ami-0123456789abcdef0", nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			bin, rec := t.TempDir(), t.TempDir()
			if err := os.WriteFile(filepath.Join(bin, "aws"), []byte(baseFakeAWS()), 0o755); err != nil {
				t.Fatal(err)
			}
			args := append([]string{filepath.Join(scriptsDir(t), "build-image.sh"), "video", "2026-11-24", "--yes"}, c.args...)
			cmd := exec.Command("bash", args...)
			cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "MM_REC="+rec, "MM_POLL_SECONDS=0")
			out, _ := cmd.CombinedOutput()
			got := string(out)
			var launch string
			for _, l := range strings.Split(recorded(rec, "aws.log"), "\n") {
				if strings.HasPrefix(l, "ec2 run-instances") {
					launch = l
				}
			}
			if !strings.Contains(launch, "--image-id "+c.wantBase+" ") {
				t.Fatalf("launched from the wrong base (want %s): %q\n%s", c.wantBase, launch, got)
			}
			for _, w := range c.want {
				if !strings.Contains(got, w) {
					t.Errorf("missing %q:\n%s", w, got)
				}
			}
			if strings.Contains(got, "UNEXPECTED") {
				t.Errorf("unexpected aws call:\n%s", got)
			}
		})
	}
	bad := exec.Command("bash", filepath.Join(scriptsDir(t), "build-image.sh"), "video", "2026-11-24", "--dry-run", "--yes", "--base-ami", "not-an-ami")
	if out, err := bad.CombinedOutput(); err == nil || !strings.Contains(string(out), "--base-ami must be") {
		t.Errorf("a malformed --base-ami must be refused: %v\n%s", err, out)
	}
}

// A family that compiles CUDA code stops in its first minutes when the base
// image has no nvcc; other families only record what is there.
func TestPreflightStopsEarlyWithoutTheCudaCompiler(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("no bash")
	}
	smi := "#!/bin/bash\necho 620.70.06\n"
	for _, c := range []struct {
		name      string
		needsNvcc bool
		haveNvcc  bool
		wantOK    bool
		want      string
	}{
		{"restore without nvcc: stops, says why and what to do", true, false, false, "this base image has no nvcc at"},
		{"restore with nvcc: continues", true, true, true, "preflight: driver 620.70.06"},
		{"video without nvcc: continues (it compiles nothing)", false, false, true, "preflight: driver 620.70.06"},
		{"no nvidia-smi at all: recorded as unknown, never a stop", false, false, true, "preflight: driver unknown"},
	} {
		t.Run(c.name, func(t *testing.T) {
			fakes := map[string]string{"aws": fakeAWS, "nvidia-smi": smi}
			if strings.Contains(c.name, "no nvidia-smi") {
				fakes["nvidia-smi"] = "#!/bin/sh\nexit 127\n"
			}
			bin, rec := fakeBin(t, fakes)
			cuda := filepath.Join(t.TempDir(), "cuda-12.8")
			if err := os.MkdirAll(filepath.Join(cuda, "bin"), 0o755); err != nil {
				t.Fatal(err)
			}
			if c.haveNvcc {
				if err := os.WriteFile(filepath.Join(cuda, "bin", "nvcc"), []byte("#!/bin/sh\n"), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			env := []string{"CUDA_HOME_DIR=" + cuda}
			if c.needsNvcc {
				env = append(env, "MM_NEEDS_NVCC=1")
			}
			out, err, _ := runCommon(t, bin, rec, "step_preflight; echo PREFLIGHT-PASSED", env...)
			said := recorded(rec, "s3/restore.status") + recorded(rec, "s3/restore.failed")
			if (err == nil) != c.wantOK || strings.Contains(out, "PREFLIGHT-PASSED") != c.wantOK {
				t.Fatalf("ok=%v want %v\n%s\n%s", err == nil, c.wantOK, out, said)
			}
			if !strings.Contains(said, c.want) {
				t.Errorf("missing %q:\n%s", c.want, said)
			}
			if !c.wantOK && !strings.Contains(said, "pinned base") {
				t.Errorf("the failure must say how to fix it:\n%s", said)
			}
		})
	}
	// The order: preflight runs right after the base packages, before ffmpeg and the 34 GB unpack.
	out, err := exec.Command("bash", filepath.Join(scriptsDir(t), "provision-restore.sh"), "--dry-run", "--date", "2026-11-24").CombinedOutput()
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	a, b, u := strings.Index(s, "apt: base packages"), strings.Index(s, "preflight:"), strings.Index(s, "s3: download and unpack")
	if a < 0 || b < a || u < b {
		t.Errorf("preflight must come after base packages and before the unpack (%d %d %d)", a, b, u)
	}
}
