package ir

import (
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

var (
	reConfigID       = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)
	reMasID          = regexp.MustCompile(`^[1-9]\d*$`)
	reFlatpakID      = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]*(?:\.[A-Za-z_][A-Za-z0-9_-]*){2,}$`)
	reFlatpakToken   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	rePacmanName     = regexp.MustCompile(`^[A-Za-z0-9@_+][A-Za-z0-9@._+-]*$`)
	reLaunchLabel    = regexp.MustCompile(`^[A-Za-z0-9.-]+$`)
	reCustomToolName = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)
	reSystemdName    = regexp.MustCompile(`^[A-Za-z0-9_.@-]+(?:\.service)?$`)
	reProvisionName  = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.@-]*$`)
	reExtensionName  = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_-]*$`)
	reExtensionType  = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_-]*$`)
	reRepoToken      = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_./-]*$`)
	reBrewTap        = regexp.MustCompile(`^[\w-]+/[\w-]+$`)
	reSHA256         = regexp.MustCompile(`^[a-fA-F0-9]{64}$`)
	reSHA256Lower    = regexp.MustCompile(`^[a-f0-9]{64}$`)
	reTeamID         = regexp.MustCompile(`^[A-Z0-9]{10}$`)
	reLimaName       = regexp.MustCompile(`^[a-z][a-z0-9-]{0,29}$`)
	reVMName         = regexp.MustCompile(`^[a-z][a-z0-9-]{0,39}$`)
	reAbsNonRootPath = regexp.MustCompile(`^/(?:[a-zA-Z0-9_-]+/)*[a-zA-Z0-9_-]+$`)
	reArchiveMember  = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_./+-]*$`)
	reOCIImage       = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]*/[A-Za-z0-9._:/-]+@sha256:[a-f0-9]{64}$`)
	reAndroidImage   = regexp.MustCompile(`^system-images;android-[0-9]+;[a-z0-9_]+;(arm64-v8a|x86_64)$`)
	reAndroidDevice  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)
	reIOSRuntime     = regexp.MustCompile(`^com\.apple\.CoreSimulator\.SimRuntime\.iOS-[0-9]+(?:-[0-9]+)*$`)
	reIOSDeviceType  = regexp.MustCompile(`^com\.apple\.CoreSimulator\.SimDeviceType\.[A-Za-z0-9-]+$`)
	reIOSVersion     = regexp.MustCompile(`^[0-9]+(?:\.[0-9]+)*$`)
	reInstanceName   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)
	reComposeProject = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)
	reCuaSize        = regexp.MustCompile(`^(?i)[1-9][0-9]*(?:MB|GB|M|G)$`)
	reIPv4Octet      = regexp.MustCompile(`^(0|[1-9][0-9]{0,2})$`)
)

func ValidConfigID(s string) bool       { return reConfigID.MatchString(s) }
func ValidLaunchLabel(s string) bool    { return reLaunchLabel.MatchString(s) }
func ValidCustomToolName(s string) bool { return reCustomToolName.MatchString(s) }
func ValidSystemdName(s string) bool    { return reSystemdName.MatchString(s) }
func ValidProvisionName(s string) bool  { return reProvisionName.MatchString(s) }
func ValidExtensionName(s string) bool  { return reExtensionName.MatchString(s) }
func ValidExtensionType(s string) bool  { return reExtensionType.MatchString(s) }
func ValidRepoToken(s string) bool      { return reRepoToken.MatchString(s) }
func ValidBrewTap(s string) bool        { return reBrewTap.MatchString(s) }
func ValidSHA256(s string) bool         { return reSHA256.MatchString(s) }
func ValidSHA256Lower(s string) bool    { return reSHA256Lower.MatchString(s) }
func ValidTeamID(s string) bool         { return reTeamID.MatchString(s) }
func ValidLimaName(s string) bool       { return reLimaName.MatchString(s) }
func ValidVMName(s string) bool         { return reVMName.MatchString(s) }
func ValidAbsNonRootPath(s string) bool { return reAbsNonRootPath.MatchString(s) }
func ValidArchiveMember(s string) bool  { return reArchiveMember.MatchString(s) }
func ValidOCIImage(s string) bool       { return reOCIImage.MatchString(s) }
func ValidAndroidImage(s string) bool   { return reAndroidImage.MatchString(s) }
func ValidAndroidDevice(s string) bool  { return reAndroidDevice.MatchString(s) }
func ValidIOSRuntime(s string) bool     { return reIOSRuntime.MatchString(s) }
func ValidIOSDeviceType(s string) bool  { return reIOSDeviceType.MatchString(s) }
func ValidIOSVersion(s string) bool     { return reIOSVersion.MatchString(s) }
func ValidInstanceName(s string) bool   { return reInstanceName.MatchString(s) }
func ValidComposeProject(s string) bool { return reComposeProject.MatchString(s) }
func ValidCuaSize(s string) bool        { return reCuaSize.MatchString(s) }
func ValidFlatpakToken(s string) bool   { return reFlatpakToken.MatchString(s) }

// ValidPackageName enforces exact package naming rules for strict backends.
func ValidPackageName(manager PackageManager, name string) bool {
	if name == "" || strings.ContainsRune(name, 0) {
		return false
	}
	switch manager {
	case ManagerMas:
		return reMasID.MatchString(name)
	case ManagerFlatpak:
		return reFlatpakID.MatchString(name)
	case ManagerPacman:
		return rePacmanName.MatchString(name)
	default:
		return true
	}
}

// ValidHTTPSURL allows credential-free HTTPS URLs without NUL bytes.
func ValidHTTPSURL(raw string) bool {
	if raw == "" || strings.ContainsRune(raw, 0) {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	return u.Scheme == "https" && u.Host != "" && u.User == nil
}

// ValidIPv4 parses canonical IPv4 without leading zeros and returns the four octets.
func ValidIPv4(raw string) ([4]int, bool) {
	var octets [4]int
	parts := strings.Split(raw, ".")
	if len(parts) != 4 {
		return octets, false
	}
	for i, p := range parts {
		if !reIPv4Octet.MatchString(p) {
			return octets, false
		}
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 || n > 255 {
			return octets, false
		}
		octets[i] = n
	}
	return octets, true
}

// ValidateFirecrackerSubnet checks for an aligned RFC1918 IPv4 /30 subnet.
func ValidateFirecrackerSubnet(subnet string) error {
	parts := strings.Split(subnet, "/")
	if len(parts) != 2 || parts[1] != "30" {
		return fmt.Errorf("Firecracker subnet must be an aligned private IPv4 /30")
	}
	octets, ok := ValidIPv4(parts[0])
	if !ok {
		return fmt.Errorf("invalid Firecracker IPv4 address in subnet %q", subnet)
	}
	private := octets[0] == 10 ||
		(octets[0] == 172 && octets[1] >= 16 && octets[1] <= 31) ||
		(octets[0] == 192 && octets[1] == 168)
	if !private || octets[3]%4 != 0 {
		return fmt.Errorf("Firecracker subnet must be an aligned private IPv4 /30")
	}
	return nil
}

// ValidPositional rejects empty, flag-like, or control-containing CLI positional strings.
func ValidPositional(value string) bool {
	return value != "" && !strings.HasPrefix(value, "-") && !strings.ContainsAny(value, "\x00\r\n")
}
