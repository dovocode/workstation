package resources

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/dovocode/workstation/internal/ir"
)

var (
	rpmEnv        = map[string]string{"LC_ALL": "C"}
	rpmArchRe     = regexp.MustCompile(`^[A-Za-z0-9_]+$`)
	rpmVersionRe  = regexp.MustCompile(`^\d+:[A-Za-z0-9._+~^]+-[A-Za-z0-9._+~^]+\.[A-Za-z0-9_]+$`)
	rpmAvailRe    = regexp.MustCompile(`(?i)^Available packages\s*$`)
	rpmInstRe     = regexp.MustCompile(`(?i)^Installed packages\s*$`)
	rpmWrapLineRe = regexp.MustCompile(`(?m)^(\S+\.\S+)\n[ \t]+(\S+\s+\S+)`)
)

type rpmCandidate struct {
	version   string
	native    bool
	available bool
}

// ResolveRpmVersion resolves the newest listed RPM candidate for the requested or native architecture.
func ResolveRpmVersion(ctx context.Context, res ir.Resource, runner Runner) (string, error) {
	var arch string
	var err error
	if qc := QueryCacheFromContext(ctx); qc != nil {
		arch, err = qc.RpmArch(ctx, runner)
	} else {
		var archOut CommandResult
		archOut, err = RequireSuccess(ctx, runner, "rpm", []string{"--eval", "%{_arch}"}, RunOptions{Environment: rpmEnv})
		if err == nil {
			arch = strings.TrimSpace(archOut.Stdout)
		}
	}
	if err != nil {
		return "", err
	}
	if !rpmArchRe.MatchString(arch) {
		return "", fmt.Errorf("RPM did not report a valid native architecture")
	}
	listOut, err := RequireSuccess(ctx, runner, string(res.Manager), []string{"--quiet", "--color=never", "list", res.Name}, RunOptions{Environment: rpmEnv})
	if err != nil {
		return "", err
	}

	collapsed := rpmWrapLineRe.ReplaceAllString(listOut.Stdout, "$1 $2")
	var candidates []rpmCandidate
	available := false
	for _, line := range strings.Split(collapsed, "\n") {
		trimmed := strings.TrimSpace(line)
		if rpmAvailRe.MatchString(trimmed) {
			available = true
			continue
		}
		if rpmInstRe.MatchString(trimmed) {
			available = false
			continue
		}
		cand, ok, err := parseRpmCandidate(line, res, arch, available)
		if err != nil {
			return "", err
		}
		if ok {
			candidates = append(candidates, cand)
		}
	}
	slices.SortStableFunc(candidates, func(a, b rpmCandidate) int {
		if a.available != b.available {
			if a.available {
				return -1
			}
			return 1
		}
		if a.native != b.native {
			if a.native {
				return -1
			}
			return 1
		}
		return 0
	})
	if len(candidates) == 0 {
		return "", fmt.Errorf("%s has no installation candidate for %s", res.Manager, res.Name)
	}
	return candidates[0].version, nil
}

// InspectRpmPackage reads exact epoch/version/release/architecture tuples from RPM's installed database.
func InspectRpmPackage(ctx context.Context, res ir.Resource, runner Runner) (Inspection, error) {
	out, err := runner.Run(ctx, "rpm", []string{"-q", "--qf", "%{EPOCHNUM}:%{VERSION}-%{RELEASE}.%{ARCH}\n", res.Name}, RunOptions{Environment: rpmEnv})
	if err != nil {
		return Inspection{}, err
	}
	if out.ExitCode != 0 {
		if out.ExitCode == 1 && strings.TrimSpace(out.Stdout) == fmt.Sprintf("package %s is not installed", res.Name) && strings.TrimSpace(out.Stderr) == "" {
			return Inspection{Present: false, Matches: false}, nil
		}
		msg := strings.TrimSpace(out.Stderr)
		if msg == "" {
			msg = strings.TrimSpace(out.Stdout)
		}
		return Inspection{}, fmt.Errorf("rpm query failed for %s (%d): %s", res.Name, out.ExitCode, msg)
	}

	versions := strings.Split(strings.TrimSpace(out.Stdout), "\n")
	for _, v := range versions {
		if !rpmVersionRe.MatchString(v) {
			return Inspection{}, fmt.Errorf("RPM returned invalid installed versions for %s", res.Name)
		}
	}
	var installedVersion string
	if res.LockedVersion != "" {
		for _, v := range versions {
			if v == res.LockedVersion {
				installedVersion = v
				break
			}
		}
		if installedVersion == "" {
			reqArch := res.LockedVersion[strings.LastIndex(res.LockedVersion, ".")+1:]
			for _, v := range versions {
				if strings.HasSuffix(v, "."+reqArch) {
					installedVersion = v
					break
				}
			}
		}
	}
	if installedVersion == "" && len(versions) > 0 {
		installedVersion = versions[0]
	}
	if installedVersion == "" {
		return Inspection{}, fmt.Errorf("RPM reported no installed version for %s", res.Name)
	}
	matches := res.LockedVersion == "" || installedVersion == res.LockedVersion
	return Inspection{Present: true, Matches: matches, InstalledVersion: installedVersion}, nil
}

// PrepareRpmPackage validates an RPM mutation and separates targets for native batching.
func PrepareRpmPackage(ctx context.Context, res ir.Resource, runner Runner, before *Inspection) (*PackageCommand, error) {
	var insp Inspection
	if before != nil {
		insp = *before
	} else {
		var err error
		insp, err = InspectRpmPackage(ctx, res, runner)
		if err != nil {
			return nil, err
		}
	}
	if insp.Matches {
		return nil, nil
	}
	operation := "install"
	spec := res.Name
	if res.LockedVersion != "" {
		desired := res.LockedVersion
		if !rpmVersionRe.MatchString(desired) {
			return nil, fmt.Errorf("invalid RPM lock version for %s: %s", res.Name, desired)
		}
		lastDot := strings.LastIndex(desired, ".")
		arch := desired[lastDot+1:]
		name := res.Name
		if strings.HasSuffix(name, "."+arch) {
			name = strings.TrimSuffix(name, "."+arch)
		}
		spec = name + "-" + desired
		if insp.InstalledVersion != "" && strings.HasSuffix(insp.InstalledVersion, "."+arch) {
			current := insp.InstalledVersion[:strings.LastIndex(insp.InstalledVersion, ".")]
			target := desired[:lastDot]
			cmpOut, err := RequireSuccess(ctx, runner, "rpm", []string{"--eval", fmt.Sprintf(`%%{lua:print(rpm.vercmp("%s", "%s"))}`, current, target)}, RunOptions{Environment: rpmEnv})
			if err != nil {
				return nil, err
			}
			cmp := strings.TrimSpace(cmpOut.Stdout)
			if cmp != "-1" && cmp != "0" && cmp != "1" {
				return nil, fmt.Errorf("RPM could not compare versions for %s", res.Name)
			}
			if cmp == "1" {
				operation = "downgrade"
			}
		}
	}
	return &PackageCommand{
		Command: "sudo",
		Args:    []string{string(res.Manager), operation, "-y"},
		Targets: []string{spec},
	}, nil
}

func parseRpmCandidate(line string, res ir.Resource, arch string, available bool) (rpmCandidate, bool, error) {
	fields := strings.Fields(line)
	if len(fields) < 3 {
		return rpmCandidate{}, false, nil
	}
	nameArch, evr := fields[0], fields[1]
	dot := strings.LastIndex(nameArch, ".")
	if dot <= 0 || dot >= len(nameArch)-1 {
		return rpmCandidate{}, false, nil
	}
	name := nameArch[:dot]
	candArch := nameArch[dot+1:]
	if nameArch != res.Name && (name != res.Name || (candArch != arch && candArch != "noarch")) {
		return rpmCandidate{}, false, nil
	}
	version := evr + "." + candArch
	if !strings.Contains(evr, ":") {
		version = "0:" + version
	}
	if !rpmVersionRe.MatchString(version) {
		return rpmCandidate{}, false, fmt.Errorf("%s reported an invalid RPM version for %s: %s", res.Manager, res.Name, version)
	}
	return rpmCandidate{version: version, native: candArch == arch, available: available}, true, nil
}
