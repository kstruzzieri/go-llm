package tools

// Cross-platform tests for the bwrap policy layer (#441): the broad-root
// predicate and (from Task 3) the argv builder run on every CI platform, the
// same discipline seatbelt.go uses for SBPL rendering.

import (
	"math"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestBwrapBroadRoot(t *testing.T) {
	cases := []struct {
		path string
		want bool
	}{
		{"/", true},
		{"/bin", true},
		{"/boot", true},
		{"/dev", true},
		{"/etc", true},
		{"/home", true},
		{"/lib", true},
		{"/lib32", true},
		{"/lib64", true},
		{"/lost+found", true},
		{"/media", true},
		{"/mnt", true},
		{"/nix", true},
		{"/opt", true},
		{"/proc", true},
		{"/root", true},
		{"/run", true},
		{"/sbin", true},
		{"/snap", true},
		{"/srv", true},
		{"/sys", true},
		{"/tmp", true},
		{"/usr", true},
		{"/var", true},
		{"/home/user", false},
		{"/home/user/proj", false},
		{"/usr/bin", false},
		{"/data", false},
		{"/workspaces", false},
		{"usr", false},
		{"", false},
	}
	for _, tc := range cases {
		if got := bwrapBroadRoot(tc.path); got != tc.want {
			t.Errorf("bwrapBroadRoot(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}
}

func validBwrapPolicy() bwrapPolicy {
	return bwrapPolicy{
		workspaceRoot:   "/home/u/proj",
		exePath:         "/usr/bin/go",
		chdir:           "/home/u/proj/sub",
		systemReadRoots: []string{"/usr/lib", "/usr/bin"},
		topLevelDirs:    []string{"/lib"},
		topLevelLinks:   map[string]string{"/bin": "usr/bin"},
		etcLiterals:     []string{"/etc/ld.so.cache"},
		payloadEnv:      []string{"PATH=/usr/bin", "HOME=/home/u", "TMPDIR=/tmp"},
		allowNetwork:    false,
		tmpfsSizeBytes:  536870912,
	}
}

func TestBuildBwrapArgsFullPolicy(t *testing.T) {
	got, err := buildBwrapArgs(validBwrapPolicy())
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"--unshare-user", "--disable-userns", "--unshare-pid",
		"--unshare-ipc", "--unshare-uts", "--unshare-net",
		"--die-with-parent", "--new-session", "--cap-drop", "ALL",
		"--clearenv",
		"--setenv", "PATH", "/usr/bin",
		"--setenv", "HOME", "/home/u",
		"--setenv", "TMPDIR", "/tmp",
		"--proc", "/proc", "--dev", "/dev",
		"--size", "536870912", "--tmpfs", "/dev/shm",
		"--ro-bind", "/usr/bin", "/usr/bin",
		"--ro-bind", "/usr/lib", "/usr/lib",
		"--ro-bind", "/lib", "/lib",
		"--symlink", "usr/bin", "/bin",
		"--ro-bind", "/etc/ld.so.cache", "/etc/ld.so.cache",
		"--size", "536870912", "--tmpfs", "/tmp",
		"--bind", "/home/u/proj", "/home/u/proj",
		"--chdir", "/home/u/proj/sub",
		"--remount-ro", "/dev",
		"--remount-ro", "/",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("argv mismatch:\n got %q\nwant %q", got, want)
	}
}

func TestBuildBwrapArgsAllowNetworkOmitsUnshareNet(t *testing.T) {
	p := validBwrapPolicy()
	p.allowNetwork = true
	got, err := buildBwrapArgs(p)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"--unshare-user", "--disable-userns", "--unshare-pid",
		"--unshare-ipc", "--unshare-uts",
		"--die-with-parent", "--new-session", "--cap-drop", "ALL",
		"--clearenv",
		"--setenv", "PATH", "/usr/bin",
		"--setenv", "HOME", "/home/u",
		"--setenv", "TMPDIR", "/tmp",
		"--proc", "/proc", "--dev", "/dev",
		"--size", "536870912", "--tmpfs", "/dev/shm",
		"--ro-bind", "/usr/bin", "/usr/bin",
		"--ro-bind", "/usr/lib", "/usr/lib",
		"--ro-bind", "/lib", "/lib",
		"--symlink", "usr/bin", "/bin",
		"--ro-bind", "/etc/ld.so.cache", "/etc/ld.so.cache",
		"--size", "536870912", "--tmpfs", "/tmp",
		"--bind", "/home/u/proj", "/home/u/proj",
		"--chdir", "/home/u/proj/sub",
		"--remount-ro", "/dev",
		"--remount-ro", "/",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("argv mismatch:\n got %q\nwant %q", got, want)
	}
}

func TestBuildBwrapArgsNoCapOmitsSizes(t *testing.T) {
	p := validBwrapPolicy()
	p.tmpfsSizeBytes = 0
	got, err := buildBwrapArgs(p)
	if err != nil {
		t.Fatal(err)
	}
	joined := " " + strings.Join(got, " ") + " "
	if strings.Contains(joined, " --size ") {
		t.Fatalf("uncapped policy emitted --size: %q", got)
	}
	for _, tmpfs := range []string{" --tmpfs /dev/shm ", " --tmpfs /tmp "} {
		if !strings.Contains(joined, tmpfs) {
			t.Fatalf("uncapped policy lost private mount %q: %q", tmpfs, got)
		}
	}
}

func TestBuildBwrapArgsSplitLayoutDirs(t *testing.T) {
	p := validBwrapPolicy()
	p.topLevelDirs = []string{"/lib64", "/bin"}
	p.topLevelLinks = nil
	got, err := buildBwrapArgs(p)
	if err != nil {
		t.Fatal(err)
	}
	joined := " " + strings.Join(got, " ") + " "
	for _, bind := range []string{" --ro-bind /bin /bin ", " --ro-bind /lib64 /lib64 "} {
		if !strings.Contains(joined, bind) {
			t.Fatalf("split layout bind missing %q: %q", bind, got)
		}
	}
	if strings.Contains(joined, "--symlink") {
		t.Fatalf("split layout emitted symlinks: %q", got)
	}
}

func TestBuildBwrapArgsBindsCanonicalRootAtAliasDestination(t *testing.T) {
	p := validBwrapPolicy()
	p.systemReadRoots = []string{"/usr/lib"}
	p.systemRootAliases = map[string]string{"/usr/lib64": "/usr/lib"}
	p.topLevelDirs = nil
	p.topLevelLinks = map[string]string{"/lib64": "usr/lib64"}

	got, err := buildBwrapArgs(p)
	if err != nil {
		t.Fatal(err)
	}
	joined := " " + strings.Join(got, " ") + " "
	want := " --ro-bind /usr/lib /usr/lib64 --symlink usr/lib64 /lib64 "
	if !strings.Contains(joined, want) {
		t.Fatalf("buildBwrapArgs(alias) = %q, want ordered sequence %q", got, want)
	}
	if bad := " --ro-bind /usr/lib64 /usr/lib64 "; strings.Contains(joined, bad) {
		t.Fatalf("buildBwrapArgs(alias) uses mutable symlink source %q: %q", bad, got)
	}
}

func TestBuildBwrapArgsDeterministicUnderShuffledInputs(t *testing.T) {
	a := validBwrapPolicy()
	a.systemReadRoots = []string{"/usr/lib", "/usr/bin", "/usr/share", "/usr/lib"}
	a.etcLiterals = []string{"/etc/ld.so.conf", "/etc/ld.so.cache"}
	b := validBwrapPolicy()
	b.systemReadRoots = []string{"/usr/share", "/usr/bin", "/usr/lib"}
	b.etcLiterals = []string{"/etc/ld.so.cache", "/etc/ld.so.conf"}
	gotA, errA := buildBwrapArgs(a)
	gotB, errB := buildBwrapArgs(b)
	if errA != nil || errB != nil {
		t.Fatalf("errs: %v %v", errA, errB)
	}
	if !slices.Equal(gotA, gotB) {
		t.Fatalf("shuffled inputs changed output:\n a %q\n b %q", gotA, gotB)
	}
}

func TestBuildBwrapArgsRejections(t *testing.T) {
	cases := map[string]struct {
		mutate func(*bwrapPolicy)
		frag   string
	}{
		"broad workspace":        {func(p *bwrapPolicy) { p.workspaceRoot = "/usr" }, "workspace"},
		"relative workspace":     {func(p *bwrapPolicy) { p.workspaceRoot = "home/u/proj" }, "workspace"},
		"non-clean workspace":    {func(p *bwrapPolicy) { p.workspaceRoot = "/home/u/../u/proj" }, "workspace"},
		"non-clean executable":   {func(p *bwrapPolicy) { p.exePath = "/usr//bin/go" }, "executable"},
		"broad executable":       {func(p *bwrapPolicy) { p.exePath = "/usr" }, "executable"},
		"empty chdir":            {func(p *bwrapPolicy) { p.chdir = "" }, "chdir"},
		"chdir outside ws":       {func(p *bwrapPolicy) { p.chdir = "/home/u/other" }, "chdir"},
		"chdir prefix trick":     {func(p *bwrapPolicy) { p.chdir = "/home/u/proj-evil" }, "chdir"},
		"broad system root":      {func(p *bwrapPolicy) { p.systemReadRoots = []string{"/usr"} }, "system read root"},
		"depth-1 system root":    {func(p *bwrapPolicy) { p.systemReadRoots = []string{"/data"} }, "two components deep"},
		"root covers workspace":  {func(p *bwrapPolicy) { p.systemReadRoots = []string{"/home/u"} }, "covers the workspace"},
		"relative system root":   {func(p *bwrapPolicy) { p.systemReadRoots = []string{"usr/lib"} }, "system read root"},
		"ws equals system root":  {func(p *bwrapPolicy) { p.systemReadRoots = []string{"/home/u/proj"} }, "covers the workspace"},
		"alias dest off-list":    {func(p *bwrapPolicy) { p.systemRootAliases = map[string]string{"/opt/lib64": "/usr/lib"} }, "alias destination"},
		"alias source missing":   {func(p *bwrapPolicy) { p.systemRootAliases = map[string]string{"/usr/lib64": "/opt/lib"} }, "uncollected source"},
		"alias dest canonical":   {func(p *bwrapPolicy) { p.systemRootAliases = map[string]string{"/usr/lib": "/usr/lib"} }, "already canonical"},
		"etc outside /etc":       {func(p *bwrapPolicy) { p.etcLiterals = []string{"/home/u/x"} }, "/etc"},
		"etc root itself":        {func(p *bwrapPolicy) { p.etcLiterals = []string{"/etc"} }, "/etc"},
		"layout dir off-list":    {func(p *bwrapPolicy) { p.topLevelDirs = []string{"/opt"} }, "layout"},
		"link dest off-list":     {func(p *bwrapPolicy) { p.topLevelLinks = map[string]string{"/opt": "usr/opt"} }, "layout"},
		"link target absolute":   {func(p *bwrapPolicy) { p.topLevelLinks = map[string]string{"/bin": "/usr/bin"} }, "layout"},
		"link target empty":      {func(p *bwrapPolicy) { p.topLevelLinks = map[string]string{"/bin": ""} }, "layout"},
		"layout dest both forms": {func(p *bwrapPolicy) { p.topLevelDirs = []string{"/bin"} }, "layout"},
		"negative tmpfs size":    {func(p *bwrapPolicy) { p.tmpfsSizeBytes = -1 }, "tmpfs"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			p := validBwrapPolicy()
			tc.mutate(&p)
			if _, err := buildBwrapArgs(p); err == nil {
				t.Fatalf("accepted invalid policy")
			} else if !strings.Contains(err.Error(), tc.frag) {
				t.Fatalf("error %q must mention %q", err, tc.frag)
			}
		})
	}
}

func TestBuildBwrapArgsPayloadEnvRejections(t *testing.T) {
	cases := map[string][]string{
		"malformed entry": {"PATH"},
		"empty name":      {"=x"},
		"duplicate name":  {"PATH=/usr/bin", "PATH=/bin"},
		"non-allowlisted": {"LD_PRELOAD=/evil.so"},
		"lowercase name":  {"path=/usr/bin"},
	}
	for name, env := range cases {
		t.Run(name, func(t *testing.T) {
			p := validBwrapPolicy()
			p.payloadEnv = env
			if _, err := buildBwrapArgs(p); err == nil {
				t.Fatal("accepted invalid payload env")
			} else if !strings.Contains(err.Error(), "payload env") {
				t.Fatalf("error %q must mention payload env", err)
			}
		})
	}
}

func TestBwrapMemoryCapBytes(t *testing.T) {
	if got, err := bwrapMemoryCapBytes(0); err != nil || got != 0 {
		t.Fatalf("zero cap = (%d, %v), want (0, nil)", got, err)
	}
	if got, err := bwrapMemoryCapBytes(256); err != nil || got != 268435456 {
		t.Fatalf("256MiB cap = (%d, %v), want (268435456, nil)", got, err)
	}
	// Literal expectations, never derived from the bound under test: a
	// self-referential bound cannot detect a wrong (or arch-dependent) one.
	// 4 GiB must be accepted on every architecture, including 32-bit where
	// math.MaxInt/(1024*1024) is only 2047.
	if got, err := bwrapMemoryCapBytes(4096); err != nil || got != 4294967296 {
		t.Fatalf("4096MiB cap = (%d, %v), want (4294967296, nil) on every arch", got, err)
	}
	if strconv.IntSize == 64 {
		overflowMB := int64(math.MaxInt64/(1024*1024) + 1)
		if _, err := bwrapMemoryCapBytes(int(overflowMB)); err == nil {
			t.Fatal("overflowing cap accepted")
		}
	}
	if _, err := bwrapMemoryCapBytes(-1); err == nil {
		t.Fatal("negative cap accepted")
	}
}

func TestBwrapConfigSupport(t *testing.T) {
	if err := bwrapConfigSupport(SandboxConfig{Runtime: SandboxRuntimeBwrap, CPULimit: 0.5}); err == nil ||
		!strings.Contains(err.Error(), "cannot enforce CPULimit") {
		t.Fatalf("CPULimit must be rejected: %v", err)
	}
	if err := bwrapConfigSupport(SandboxConfig{
		Runtime: SandboxRuntimeBwrap, MemoryCapMB: 4096,
	}); err != nil {
		t.Fatalf("4 GiB cap must be supported on every arch: %v", err)
	}
	if err := bwrapConfigSupport(SandboxConfig{
		Runtime: SandboxRuntimeBwrap, MemoryCapMB: 512, AllowNetwork: true,
		DropCaps: []string{"NET_RAW"},
	}); err != nil {
		t.Fatalf("supported config rejected: %v", err)
	}
}

// TestBwrapConfigSupportToolchainFields pins the #440 rule for the declared
// toolchain fields (#722, #883): bwrap enforces ReadOnlyRoots, Env and
// TempEnv, DeveloperDirectory stays macOS Seatbelt only and fails
// construction naming the field, and a declared root at or inside a TempEnv
// directory is refused.
func TestBwrapConfigSupportToolchainFields(t *testing.T) {
	base := SandboxConfig{Runtime: SandboxRuntimeBwrap}
	for _, tc := range []struct {
		name string
		mod  func(*SandboxConfig)
	}{
		{"ReadOnlyRoots", func(c *SandboxConfig) { c.ReadOnlyRoots = []string{"/opt/toolchain"} }},
		{"Env", func(c *SandboxConfig) { c.Env = []SandboxEnv{{Name: "GOPROXY", Value: "off"}} }},
		{"TempEnv", func(c *SandboxConfig) { c.TempEnv = []string{"GOCACHE"} }},
	} {
		t.Run(tc.name+" accepted", func(t *testing.T) {
			cfg := base
			tc.mod(&cfg)
			if err := bwrapConfigSupport(cfg); err != nil {
				t.Fatalf("bwrapConfigSupport(%s) = %v, want nil", tc.name, err)
			}
		})
	}
	dev := base
	dev.DeveloperDirectory = "/opt/developer"
	if err := bwrapConfigSupport(dev); err == nil || !strings.Contains(err.Error(), "DeveloperDirectory") {
		t.Fatalf("bwrapConfigSupport(DeveloperDirectory) = %v, want an error naming DeveloperDirectory", err)
	}
	if err := bwrapConfigSupport(base); err != nil {
		t.Fatalf("control config rejected: %v", err)
	}
	// The private /tmp shares the host's spelling, so a declared root at or
	// inside a TempEnv directory would be bound read-only over it.
	temp := base
	temp.TempEnv = []string{"GOCACHE"}
	temp.ReadOnlyRoots = []string{"/tmp/modcache", "/tmp/gocache-other"}
	if err := bwrapConfigSupport(temp); err != nil {
		t.Fatalf("roots beside the TempEnv directory rejected: %v", err)
	}
	for _, root := range []string{"/tmp/gocache", "/tmp/gocache/ab"} {
		temp.ReadOnlyRoots = []string{"/usr/local/go", root}
		if err := bwrapConfigSupport(temp); err == nil || !strings.Contains(err.Error(), "TempEnv GOCACHE") {
			t.Fatalf("bwrapConfigSupport(root %s over GOCACHE) = %v, want an error naming TempEnv GOCACHE", root, err)
		}
		noTemp := temp
		noTemp.TempEnv = nil
		if err := bwrapConfigSupport(noTemp); err != nil {
			t.Fatalf("root %s without TempEnv rejected: %v", root, err)
		}
	}
}

// TestBuildBwrapArgsExeBindOnlyWhenUncovered pins the executable-literal
// rule: a bind into an already read-only-mounted region fails mountpoint
// creation and is redundant, so it is emitted only for workspace-resident
// and out-of-policy executables.
func TestBuildBwrapArgsExeBindOnlyWhenUncovered(t *testing.T) {
	cases := map[string]struct {
		exe  string
		want bool
	}{
		"under system root":  {"/usr/bin/go", false},
		"under layout dir":   {"/lib/ld-musl.so", false},
		"under layout link":  {"/bin/true", false},
		"inside workspace":   {"/home/u/proj/tool", true},
		"out-of-policy path": {"/data/tools/custom", true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			p := validBwrapPolicy()
			p.exePath = tc.exe
			got, err := buildBwrapArgs(p)
			if err != nil {
				t.Fatal(err)
			}
			joined := " " + strings.Join(got, " ") + " "
			has := strings.Contains(joined, " --ro-bind "+tc.exe+" "+tc.exe+" ")
			if has != tc.want {
				t.Fatalf("exe bind present=%v, want %v: %q", has, tc.want, got)
			}
		})
	}
}

// TestBwrapReviewedPolicySets pins the compiled-in reviewed mount policy:
// any widening (or narrowing) of the execution surface must show up as an
// explicit test change, and every fixed-layout entry's usr-merge target must
// be present in the reviewed roots so benign standard layouts pass the
// collector's covered-target check.
func TestBwrapReviewedPolicySets(t *testing.T) {
	wantRoots := []string{
		"/usr/bin", "/usr/sbin", "/usr/lib", "/usr/lib32", "/usr/lib64",
		"/usr/libexec", "/usr/share",
	}
	if !slices.Equal(bwrapDefaultSystemRoots, wantRoots) {
		t.Fatalf("reviewed system roots changed: %q", bwrapDefaultSystemRoots)
	}
	wantLayout := []string{"/bin", "/sbin", "/lib", "/lib32", "/lib64"}
	if !slices.Equal(bwrapLayoutDirs, wantLayout) {
		t.Fatalf("fixed layout set changed: %q", bwrapLayoutDirs)
	}
	for _, dir := range bwrapLayoutDirs {
		if !slices.Contains(bwrapDefaultSystemRoots, "/usr"+dir) {
			t.Fatalf("layout entry %q lacks its usr-merge target /usr%s in the reviewed roots", dir, dir)
		}
	}
	wantEtc := []string{
		"/etc/ld.so.cache", "/etc/ld.so.conf", "/etc/ld.so.conf.d",
		"/etc/alternatives",
	}
	if !slices.Equal(bwrapEtcLiterals, wantEtc) {
		t.Fatalf("reviewed /etc literals changed: %q", bwrapEtcLiterals)
	}
	wantNetEtc := []string{
		"/etc/resolv.conf", "/etc/hosts", "/etc/nsswitch.conf",
		"/etc/ssl/certs", "/etc/ssl/cert.pem", "/etc/pki/tls/certs",
		"/etc/pki/ca-trust/extracted",
	}
	if !slices.Equal(bwrapNetworkEtcLiterals, wantNetEtc) {
		t.Fatalf("reviewed network /etc literals changed: %q", bwrapNetworkEtcLiterals)
	}
}

// TestBuildBwrapArgsRemountsDevReadOnly pins the /dev sink fix: --dev creates
// its own tmpfs and --size attaches to the following --tmpfs (/dev/shm), so
// without this remount a payload can fill host RAM through /dev/<file> under
// an approved memory cap, bounded by neither RLIMIT_AS nor either quota.
func TestBuildBwrapArgsRemountsDevReadOnly(t *testing.T) {
	got, err := buildBwrapArgs(validBwrapPolicy())
	if err != nil {
		t.Fatal(err)
	}
	joined := " " + strings.Join(got, " ") + " "
	if !strings.Contains(joined, " --remount-ro /dev --remount-ro / ") {
		t.Fatalf("/dev is not remounted read-only before the root remount: %q", got)
	}
}

func TestBuildBwrapArgsGitMetadata(t *testing.T) {
	p := validBwrapPolicy()
	p.gitWritable = []string{"/home/u/proj/.git/modules/m", "/home/u/proj/.git"}
	p.gitReadOnly = []string{"/home/u/proj/.git/modules", "/home/u/proj/.git/hooks", "/home/u/proj/m/.git", "/home/u/proj/.git/modules/m/config"}
	got, err := buildBwrapArgs(p)
	if err != nil {
		t.Fatal(err)
	}
	start := slices.Index(got, "--chdir")
	const ws = "/home/u/proj"
	i := -1
	for j := 0; j+2 < len(got); j++ {
		if got[j] == "--bind" && got[j+1] == ws && got[j+2] == ws {
			i = j
			break
		}
	}
	if i < 0 || start <= i {
		t.Fatalf("workspace bind or chdir missing/misordered: %q", got)
	}
	between := got[i+3 : start]
	want := []string{
		"--bind", ws + "/.git", ws + "/.git",
		"--ro-bind", ws + "/.git/hooks", ws + "/.git/hooks",
		"--ro-bind", ws + "/.git/modules", ws + "/.git/modules",
		"--bind", ws + "/.git/modules/m", ws + "/.git/modules/m",
		"--ro-bind", ws + "/.git/modules/m/config", ws + "/.git/modules/m/config",
		"--ro-bind", ws + "/m/.git", ws + "/m/.git",
	}
	// containment: GITMETA-BUILDERS
	if !slices.Equal(between, want) {
		t.Fatalf("git mounts mismatch:\n got %q\nwant %q", between, want)
	}
}

func TestBuildBwrapArgsGitMetadataRejections(t *testing.T) {
	cases := map[string]struct {
		w, r []string
		want string
	}{
		"outside workspace": {w: []string{"/other/.git"}, want: `"/other/.git" must be canonical and inside`},
		"sibling prefix":    {w: []string{"/home/u/projx/.git"}, want: `"/home/u/projx/.git" must be canonical and inside`},
		"equal workspace":   {r: []string{"/home/u/proj"}, want: `"/home/u/proj" must be canonical and inside`},
		"relative":          {w: []string{"proj/.git"}, want: `"proj/.git" must be canonical and inside`},
		"dotdot":            {r: []string{"/home/u/proj/a/../.git"}, want: `"/home/u/proj/a/../.git" must be canonical and inside`},
		"both lists":        {w: []string{"/home/u/proj/.git"}, r: []string{"/home/u/proj/.git"}, want: `"/home/u/proj/.git" is both writable and read-only`},
	}
	for name, tc := range cases {
		p := validBwrapPolicy()
		p.gitWritable, p.gitReadOnly = tc.w, tc.r
		_, err := buildBwrapArgs(p)
		// containment: GITMETA-BUILDERS
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want substring %q", name, err, tc.want)
		}
	}
}

func TestBuildBwrapArgsGitMetadataDedupesAndKeepsCallerSlices(t *testing.T) {
	p := validBwrapPolicy()
	p.gitWritable = []string{"/home/u/proj/.git/z", "/home/u/proj/.git", "/home/u/proj/.git/z"}
	p.gitReadOnly = []string{"/home/u/proj/b/.git", "/home/u/proj/a/.git", "/home/u/proj/b/.git"}
	w0, r0 := slices.Clone(p.gitWritable), slices.Clone(p.gitReadOnly)
	got, err := buildBwrapArgs(p)
	if err != nil {
		t.Fatal(err)
	}
	// containment: GITMETA-BUILDERS
	if n := strings.Count(" "+strings.Join(got, " ")+" ", " /home/u/proj/.git/z /home/u/proj/.git/z "); n != 1 {
		t.Fatalf("duplicate writable path emitted %d times: %q", n, got)
	}
	if n := strings.Count(" "+strings.Join(got, " ")+" ", " /home/u/proj/b/.git /home/u/proj/b/.git "); n != 1 {
		t.Fatalf("duplicate read-only path emitted %d times: %q", n, got)
	}
	if !slices.Equal(p.gitWritable, w0) || !slices.Equal(p.gitReadOnly, r0) {
		t.Fatalf("caller slices mutated: %q %q", p.gitWritable, p.gitReadOnly)
	}
}

func TestBuildBwrapArgsExeInWritableGitDirUnderReadOnlyContainerKeepsLiteral(t *testing.T) {
	p := validBwrapPolicy()
	p.exePath = "/home/u/proj/.git/modules/m/tool"
	p.gitReadOnly = []string{"/home/u/proj/.git/modules"}
	p.gitWritable = []string{"/home/u/proj/.git/modules/m"}
	got, err := buildBwrapArgs(p)
	if err != nil {
		t.Fatal(err)
	}
	joined := " " + strings.Join(got, " ") + " "
	exe := strings.Index(joined, " --ro-bind "+p.exePath+" "+p.exePath+" ")
	ro := strings.Index(joined, " --ro-bind /home/u/proj/.git/modules ")
	rw := strings.Index(joined, " --bind /home/u/proj/.git/modules/m ")
	// containment: GITMETA-BUILDERS
	if exe < 0 || ro < 0 || rw < 0 || exe < ro || exe < rw {
		t.Fatalf("exe literal must be present after every git mount: %q", got)
	}
}

func TestBuildBwrapArgsExeInsideGitReadOnlyIsCovered(t *testing.T) {
	p := validBwrapPolicy()
	p.exePath = "/home/u/proj/.git/hooks/pre-commit"
	p.gitReadOnly = []string{"/home/u/proj/.git/hooks"}
	got, err := buildBwrapArgs(p)
	if err != nil {
		t.Fatal(err)
	}
	joined := " " + strings.Join(got, " ") + " "
	// containment: GITMETA-BUILDERS
	if strings.Contains(joined, " --ro-bind "+p.exePath+" "+p.exePath+" ") {
		t.Fatalf("exe literal emitted inside read-only git dir: %q", got)
	}
}

func TestBuildBwrapArgsExeLiteralFollowsGitMounts(t *testing.T) {
	p := validBwrapPolicy()
	p.exePath = "/home/u/proj/.git/tool"
	p.gitWritable = []string{"/home/u/proj/.git"}
	p.gitReadOnly = []string{"/home/u/proj/.git/hooks"}
	got, err := buildBwrapArgs(p)
	if err != nil {
		t.Fatal(err)
	}
	joined := " " + strings.Join(got, " ") + " "
	exe := strings.Index(joined, " --ro-bind "+p.exePath+" ")
	hooks := strings.Index(joined, " --ro-bind /home/u/proj/.git/hooks ")
	dotgit := strings.Index(joined, " --bind /home/u/proj/.git ")
	// containment: GITMETA-BUILDERS
	if exe < 0 || hooks < 0 || dotgit < 0 || exe < hooks || exe < dotgit {
		t.Fatalf("exe literal must follow every git mount: %q", got)
	}
}

func TestBuildBwrapArgsDeclaredRootsAndToolchainEnv(t *testing.T) {
	p := validBwrapPolicy()
	p.exePath = "/usr/local/go/bin/go"
	p.declaredReadRoots = []string{"/tmp/modcache", "/usr/local/go", "/tmp/modcache"}
	p.toolchainEnv = []string{
		"GOCACHE=/tmp/gocache",
		"GOFLAGS=-buildvcs=false",
		"GOMODCACHE=/tmp/modcache",
		"GOPROXY=off",
		"GOTOOLCHAIN=local",
	}
	origRoots := slices.Clone(p.declaredReadRoots)
	got, err := buildBwrapArgs(p)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(p.declaredReadRoots, origRoots) {
		t.Fatalf("caller declaredReadRoots mutated: %q", p.declaredReadRoots)
	}
	joined := " " + strings.Join(got, " ") + " "
	// Declared roots must sit after --tmpfs /tmp (so /tmp/... roots stay visible)
	// and before --bind workspaceRoot, always as --ro-bind, sorted and deduped.
	wantMounts := " --tmpfs /tmp --ro-bind /tmp/modcache /tmp/modcache --ro-bind /usr/local/go /usr/local/go --bind /home/u/proj /home/u/proj "
	if !strings.Contains(joined, wantMounts) {
		t.Fatalf("declared root mount order mismatch:\n got %q\nwant substring %q", got, wantMounts)
	}
	if strings.Contains(joined, " --bind /tmp/modcache ") || strings.Contains(joined, " --bind /usr/local/go ") {
		t.Fatalf("declared root bound writable: %q", got)
	}
	// Executable under declared root is already covered: no redundant --ro-bind.
	if strings.Contains(joined, " --ro-bind /usr/local/go/bin/go ") {
		t.Fatalf("executable under declared root got redundant literal bind: %q", got)
	}
	// Toolchain env entries follow payloadEnv after --clearenv.
	wantEnv := " --setenv TMPDIR /tmp --setenv GOCACHE /tmp/gocache --setenv GOFLAGS -buildvcs=false --setenv GOMODCACHE /tmp/modcache --setenv GOPROXY off --setenv GOTOOLCHAIN local "
	if !strings.Contains(joined, wantEnv) {
		t.Fatalf("toolchain env args mismatch:\n got %q\nwant substring %q", got, wantEnv)
	}
	// Executable outside declared roots still keeps its literal bind.
	p2 := p
	p2.exePath = "/opt/custom/bin/tool"
	got2, err := buildBwrapArgs(p2)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(" "+strings.Join(got2, " ")+" ", " --ro-bind /opt/custom/bin/tool /opt/custom/bin/tool ") {
		t.Fatalf("uncovered executable lost its literal bind: %q", got2)
	}
}

func TestBuildBwrapArgsDeclaredRootRejections(t *testing.T) {
	cases := map[string]struct {
		root string
		frag string
	}{
		"volume root":      {"/", "broad root"},
		"top-level /usr":   {"/usr", "broad root"},
		"top-level /opt":   {"/opt", "broad root"},
		"top-level /etc":   {"/etc", "broad root"},
		"top-level /home":  {"/home", "broad root"},
		"top-level /tmp":   {"/tmp", "broad root"},
		"under /proc":      {"/proc/1", "broad root"},
		"under /dev":       {"/dev/shm", "broad root"},
		"under /sys":       {"/sys/fs", "broad root"},
		"runtime dirs":     {"/run/user", "broad root"},
		"under runtime":    {"/run/user/1000/gnupg", "broad root"},
		"relative":         {"usr/local/go", "clean absolute"},
		"non-clean":        {"/usr/local/../go", "clean absolute"},
		"control char":     {"/usr/local/\ngo", "clean absolute"},
		"equals workspace": {"/home/u/proj", "overlaps workspace"},
		"covers workspace": {"/home/u", "overlaps workspace"},
		"inside workspace": {"/home/u/proj/vendor", "overlaps workspace"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			p := validBwrapPolicy()
			p.declaredReadRoots = []string{tc.root}
			if _, err := buildBwrapArgs(p); err == nil {
				t.Fatalf("accepted invalid declared root %q", tc.root)
			} else if !strings.Contains(err.Error(), tc.frag) {
				t.Fatalf("error %q must mention %q", err, tc.frag)
			}
		})
	}
}

func TestBuildBwrapArgsToolchainEnvRejections(t *testing.T) {
	cases := map[string]struct {
		roots []string
		env   []string
		frag  string
	}{
		"malformed":           {nil, []string{"GOPROXY"}, "malformed"},
		"empty name":          {nil, []string{"=off"}, "malformed"},
		"unknown name":        {nil, []string{"LD_PRELOAD=/evil.so"}, "outside the approved table"},
		"developer dir env":   {nil, []string{"GIT_CONFIG_NOSYSTEM=1"}, "outside the approved table"},
		"wrong GOPROXY":       {nil, []string{"GOPROXY=https://proxy.golang.org"}, `GOPROXY accepts only "off"`},
		"wrong GOFLAGS":       {nil, []string{"GOFLAGS=-toolexec=/bin/sh"}, `GOFLAGS accepts only "-buildvcs=false"`},
		"wrong GOTOOLCHAIN":   {nil, []string{"GOTOOLCHAIN=auto"}, `GOTOOLCHAIN accepts only "local"`},
		"wrong GOCACHE":       {nil, []string{"GOCACHE=/home/u/cache"}, `GOCACHE accepts only "/tmp/gocache"`},
		"GOMODCACHE no roots": {nil, []string{"GOMODCACHE=/usr/local/mod"}, "inside a declared read-only root"},
		"GOMODCACHE outside":  {[]string{"/usr/local/go"}, []string{"GOMODCACHE=/opt/mod"}, "inside a declared read-only root"},
		"GOMODCACHE unclean":  {[]string{"/usr/local/go"}, []string{"GOMODCACHE=/usr/local/go/../etc"}, "inside a declared read-only root"},
		"duplicate in table":  {nil, []string{"GOPROXY=off", "GOPROXY=off"}, "duplicated"},
		"duplicates payload":  {nil, []string{"PATH=/usr/bin"}, "duplicated"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			p := validBwrapPolicy()
			p.declaredReadRoots = tc.roots
			p.toolchainEnv = tc.env
			if _, err := buildBwrapArgs(p); err == nil {
				t.Fatalf("accepted invalid toolchain env %q", tc.env)
			} else if !strings.Contains(err.Error(), tc.frag) {
				t.Fatalf("error %q must mention %q", err, tc.frag)
			}
		})
	}
}
