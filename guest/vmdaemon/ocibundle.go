package main

import (
	"encoding/json"
	"os"
	"path/filepath"

	"github.com/khasebou/firecracker-playground/internal/vmdaemonproto"
)

// afVSOCK and eperm are the two raw numbers the seccomp profile below
// needs: Linux's AF_VSOCK address family constant and the errno a denied
// socket(2) call should return. Pulled in as plain constants rather than
// syscall.AF_VSOCK/syscall.EPERM so this file reads standalone next to the
// OCI spec JSON it's producing - these are spec values, not something
// vmdaemon itself ever calls.
const (
	afVSOCK = 40
	eperm   = 1
)

// Hand-rolled subset of the OCI runtime-spec config.json - just the
// fields crun actually needs for what vmdaemon asks of it. Not a general
// OCI library on purpose: vmdaemon only ever generates one shape of
// container (a single process, no user namespace, sharing vmdaemon's own
// network namespace), so a full spec implementation would be dead
// weight.
type ociSpec struct {
	OCIVersion string     `json:"ociVersion"`
	Process    ociProcess `json:"process"`
	Root       ociRoot    `json:"root"`
	Hostname   string     `json:"hostname,omitempty"`
	Mounts     []ociMount `json:"mounts"`
	Linux      ociLinux   `json:"linux"`
}

type ociProcess struct {
	Terminal        bool     `json:"terminal"`
	User            ociUser  `json:"user"`
	Args            []string `json:"args"`
	Env             []string `json:"env,omitempty"`
	Cwd             string   `json:"cwd"`
	NoNewPrivileges bool     `json:"noNewPrivileges"`
}

type ociUser struct {
	UID uint32 `json:"uid"`
	GID uint32 `json:"gid"`
}

type ociRoot struct {
	Path     string `json:"path"`
	Readonly bool   `json:"readonly"`
}

type ociMount struct {
	Destination string   `json:"destination"`
	Type        string   `json:"type,omitempty"`
	Source      string   `json:"source,omitempty"`
	Options     []string `json:"options,omitempty"`
}

type ociLinux struct {
	Namespaces  []ociNamespace `json:"namespaces"`
	Resources   *ociResources  `json:"resources,omitempty"`
	CgroupsPath string         `json:"cgroupsPath,omitempty"`
	Seccomp     *ociSeccomp    `json:"seccomp,omitempty"`
}

type ociNamespace struct {
	Type string `json:"type"`
}

type ociResources struct {
	Memory *ociMemory `json:"memory,omitempty"`
	Pids   *ociPids   `json:"pids,omitempty"`
}

type ociMemory struct {
	Limit int64 `json:"limit"`
}

type ociPids struct {
	Limit int64 `json:"limit"`
}

// ociSeccomp is the one security-critical piece of this spec: AF_VSOCK is
// not network-namespace-scoped in Linux, so a container sharing vmdaemon's netns
// could otherwise open a vsock socket straight to the host's control
// channel regardless of any IP-level isolation. Everything else is
// allowed by default - this is a narrow deny, not a general sandboxing
// profile.
type ociSeccomp struct {
	DefaultAction string           `json:"defaultAction"`
	Architectures []string         `json:"architectures"`
	Syscalls      []ociSeccompRule `json:"syscalls"`
}

type ociSeccompRule struct {
	Names    []string        `json:"names"`
	Action   string          `json:"action"`
	ErrnoRet int             `json:"errnoRet,omitempty"`
	Args     []ociSeccompArg `json:"args,omitempty"`
}

type ociSeccompArg struct {
	Index int    `json:"index"`
	Value uint64 `json:"value"`
	Op    string `json:"op"`
}

// buildBundle writes config.json for one container into bundleDir, rooted at
// rootfsDir. Deliberately omits a "network" namespace entry: that's what
// makes the container share vmdaemon's own netns and the VM's single guest IP
// instead of getting its own.
func buildBundle(bundleDir, rootfsDir string, spec vmdaemonproto.ContainerSpec) error {
	memMax := spec.MemoryMaxBytes
	if memMax == 0 {
		memMax = defaultMemoryMaxBytes
	}
	pidsMax := spec.PidsMax
	if pidsMax == 0 {
		pidsMax = defaultPidsMax
	}

	cfg := ociSpec{
		OCIVersion: "1.0.2",
		Process: ociProcess{
			User:            ociUser{UID: 0, GID: 0},
			Args:            spec.Cmd,
			Env:             spec.Env,
			Cwd:             "/",
			NoNewPrivileges: true,
		},
		Root:     ociRoot{Path: rootfsDir, Readonly: true},
		Hostname: spec.ID,
		Mounts: []ociMount{
			{Destination: "/proc", Type: "proc", Source: "proc"},
			{Destination: "/dev", Type: "tmpfs", Source: "tmpfs",
				Options: []string{"nosuid", "strictatime", "mode=755", "size=1m"}},
		},
		Linux: ociLinux{
			Namespaces: []ociNamespace{
				{Type: "pid"}, {Type: "mount"}, {Type: "uts"}, {Type: "ipc"},
			},
			Resources: &ociResources{
				Memory: &ociMemory{Limit: memMax},
				Pids:   &ociPids{Limit: pidsMax},
			},
			CgroupsPath: "/vmdaemon/" + spec.ID,
			Seccomp: &ociSeccomp{
				DefaultAction: "SCMP_ACT_ALLOW",
				Architectures: []string{"SCMP_ARCH_X86_64"},
				Syscalls: []ociSeccompRule{
					{
						Names:    []string{"socket"},
						Action:   "SCMP_ACT_ERRNO",
						ErrnoRet: eperm,
						Args:     []ociSeccompArg{{Index: 0, Value: afVSOCK, Op: "SCMP_CMP_EQ"}},
					},
				},
			},
		},
	}

	b, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(bundleDir, "config.json"), b, 0o644)
}
