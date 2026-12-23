package resources

import (
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"syscall"
)

// SystemdUserRunOptions returns RunOptions that populate XDG_RUNTIME_DIR from
// /run/user/<uid> on Linux non-login shells when neither XDG_RUNTIME_DIR nor
// DBUS_SESSION_BUS_ADDRESS is set and a user-owned runtime directory and D-Bus
// socket already exist. It never creates a directory or session.
func SystemdUserRunOptions() RunOptions {
	if runtime.GOOS != "linux" {
		return RunOptions{}
	}
	env := discoverSystemdUserEnv("/run/user", os.Getuid(), os.LookupEnv)
	if len(env) == 0 {
		return RunOptions{}
	}
	return RunOptions{Environment: env}
}

func discoverSystemdUserEnv(runUserRoot string, uid int, lookupEnv func(string) (string, bool)) map[string]string {
	if uid < 0 {
		return nil
	}
	if v, ok := lookupEnv("XDG_RUNTIME_DIR"); ok && v != "" {
		return nil
	}
	if v, ok := lookupEnv("DBUS_SESSION_BUS_ADDRESS"); ok && v != "" {
		return nil
	}
	runtimeDir := filepath.Join(runUserRoot, strconv.Itoa(uid))
	dirInfo, err := os.Stat(runtimeDir)
	if err != nil || !dirInfo.IsDir() {
		return nil
	}
	dirStat, ok := dirInfo.Sys().(*syscall.Stat_t)
	if !ok || int(dirStat.Uid) != uid {
		return nil
	}
	busInfo, err := os.Stat(filepath.Join(runtimeDir, "bus"))
	if err != nil || busInfo.Mode()&os.ModeSocket == 0 {
		return nil
	}
	busStat, ok := busInfo.Sys().(*syscall.Stat_t)
	if !ok || int(busStat.Uid) != uid {
		return nil
	}
	return map[string]string{"XDG_RUNTIME_DIR": runtimeDir}
}
