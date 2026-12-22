package service

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/manolopro3333/cli/src/cmd"
	backupstatus "github.com/manolopro3333/cli/src/status/backup"
	spotifystatus "github.com/manolopro3333/cli/src/status/spotify"
	"github.com/manolopro3333/cli/src/utils"
)

const (
	updateCheckEvery = 6 * time.Hour
	updateRetryEvery = 10 * time.Minute
	// Spotify's updater may still be writing files when a change is first seen.
	settleDelay = 15 * time.Second
	maxBackoff  = time.Hour
	maxLogSize  = 1 << 20
)

// Start runs the background loop which keeps Spicetify applied: it updates the
// CLI when a new release is published and re-runs backup/apply whenever Spotify
// loses the patch (for example after Spotify updates itself).
//
// Patching is delegated to child processes, so that a fatal error there does not
// stop the service and a freshly updated binary is used right away.
func Start(spicetifyVersion string) {
	cmd.InitConfig(true)
	cmd.InitPaths()

	exe, err := os.Executable()
	if err != nil {
		utils.Fatal(err)
	}
	logPath := filepath.Join(filepath.Dir(cmd.GetConfigPath()), "service.log")
	writeLog(logPath, "Service started (spicetify "+spicetifyVersion+")\n")

	var nextUpdateCheck, retryAt time.Time
	backoff := time.Minute

	for {
		cfg := utils.ParseConfig(cmd.GetConfigPath())
		serviceSection := cfg.GetSection("Service")
		if !serviceSection.Key("auto_update").MustBool(true) {
			writeLog(logPath, "Service disabled in config (Service.auto_update=0), stopping.\n")
			return
		}
		interval := time.Duration(max(serviceSection.Key("interval_seconds").MustInt(60), 10)) * time.Second

		if time.Now().After(nextUpdateCheck) {
			updated, err := updateCLI(exe, logPath, spicetifyVersion)
			if updated {
				// Hand over to the new binary. Exiting also releases the old
				// executable so the next update can delete it.
				if err := exec.Command(exe, "service").Start(); err != nil {
					writeLog(logPath, "Failed to restart service: "+err.Error()+"\n")
				} else {
					return
				}
			}
			if err != nil {
				writeLog(logPath, "Update check failed: "+err.Error()+"\n")
				nextUpdateCheck = time.Now().Add(updateRetryEvery)
			} else {
				nextUpdateCheck = time.Now().Add(updateCheckEvery)
			}
		}

		switch {
		case pendingCommands() == nil:
			backoff = time.Minute
			retryAt = time.Time{}

		case time.Now().After(retryAt):
			time.Sleep(settleDelay)
			if commands := pendingCommands(); commands != nil {
				heal(exe, logPath, commands)
				if pendingCommands() != nil {
					writeLog(logPath, "Spicetify is still not applied, retrying in "+backoff.String()+"\n")
					retryAt = time.Now().Add(backoff)
					backoff = min(backoff*2, maxBackoff)
				}
			}
		}

		time.Sleep(interval)
	}
}

// pendingCommands returns the spicetify commands needed to get Spotify patched
// again, or nil when there is nothing to do.
func pendingCommands() []string {
	cfg := utils.ParseConfig(cmd.GetConfigPath())
	setting := cfg.GetSection("Setting")
	appsPath := filepath.Join(utils.ReplaceEnvVarsInString(setting.Key("spotify_path").String()), "Apps")
	prefsPath := utils.ReplaceEnvVarsInString(setting.Key("prefs_path").String())

	// These are briefly missing while Spotify is updating or being reinstalled,
	// and the status helpers below exit the process if so.
	for _, path := range []string{appsPath, prefsPath} {
		if _, err := os.Stat(path); err != nil {
			return nil
		}
	}

	spotStat := spotifystatus.Get(appsPath)
	if spotStat.IsBackupable() {
		return []string{"backup", "apply"}
	}

	backupVersion := cfg.GetSection("Backup").Key("version").MustString("")
	backStat := backupstatus.Get(prefsPath, utils.GetStateFolder("Backup"), backupVersion)
	if spotStat.IsApplied() && backStat.IsOutdated() {
		return []string{"restore", "backup", "apply"}
	}
	return nil
}

func heal(exe, logPath string, commands []string) {
	wasRunning := cmd.SpotifyIsRunning()
	if wasRunning {
		cmd.SpotifyKill()
	} else {
		// Don't open Spotify if the user had it closed.
		commands = append([]string{"-n"}, commands...)
	}

	if err := run(exe, logPath, commands...); err != nil {
		writeLog(logPath, "Reapply failed: "+err.Error()+"\n")
		if wasRunning {
			cmd.SpotifyStart()
		}
	}
}

func updateCLI(exe, logPath, spicetifyVersion string) (bool, error) {
	if spicetifyVersion == "Dev" {
		return false, nil
	}

	latest, err := utils.FetchLatestTag()
	if err != nil || latest == spicetifyVersion {
		return false, err
	}

	// update re-applies and launches Spotify on its own, so close it again if
	// the user didn't have it open.
	wasRunning := cmd.SpotifyIsRunning()
	err = run(exe, logPath, "update")
	if !wasRunning {
		cmd.SpotifyKill()
	}
	return err == nil, err
}

func run(exe, logPath string, args ...string) error {
	command := exec.Command(exe, args...)
	output, err := command.CombinedOutput()
	writeLog(logPath, "> spicetify "+strings.Join(args, " ")+"\n"+string(output))
	return err
}

func writeLog(logPath, message string) {
	flags := os.O_CREATE | os.O_WRONLY | os.O_APPEND
	if info, err := os.Stat(logPath); err == nil && info.Size() > maxLogSize {
		flags = os.O_CREATE | os.O_WRONLY | os.O_TRUNC
	}

	file, err := os.OpenFile(logPath, flags, 0600)
	if err != nil {
		return
	}
	defer file.Close()
	file.WriteString(time.Now().Format("2006-01-02 15:04:05 ") + message)
}
