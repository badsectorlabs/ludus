package main

import (
	"bytes"
	"embed"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"time"
)

func updateLudus() {
	if err := refuseLegacyHostUpdate(); err != nil {
		log.Fatal(err)
	}
	// Check for running ansible or packer processes
	// This assumes that ludus is the only thing that would run
	// packer or ansible on the system - an ok assumption for
	// a dedicated ludus machine
	ansiblePackerPIDs := Run("pgrep 'ansible|packer'", false, false)
	if ansiblePackerPIDs != "Command processed (no output)." {
		log.Fatal(`Ansible or Packer processes are running on this host.
Refusing to update to prevent interruption of template builds
or range deployments.`)
	}

	// Check if we are /opt/ludus/ludus-server, if so, refuse to update
	// If we're feeling froggy, we could pull ourselves out of /proc/pid/exe and allow in-place upgrades
	if ludusPath == ludusInstallPath {
		log.Fatal(`You are attempting to run update from the install location.
Refusing to continue as the install process removes this binary.
Move the updated binary to a different location and run it with --update to complete the update.`)
	}

	loadConfig()
	if offlineDeps != "" {
		if !config.AirgappedInstall || noAnsibleUpdate || !filepath.IsAbs(offlineDeps) {
			log.Fatal("--offline-deps requires an absolute directory on an air-gapped installation and cannot be combined with --no-dep-update")
		}
		requirements, err := embeddedAnsbileDir.ReadFile("ansible/requirements.yml")
		if err != nil {
			log.Fatal(err)
		}
		if err := validateAnsiblePayload(requirements, offlineDeps); err != nil {
			log.Fatalf("Invalid offline dependency payload: %v", err)
		}
	} else if config.AirgappedInstall && !noAnsibleUpdate {
		log.Fatal("Use the offline update kit for an air-gapped LXC.")
	}

	// Stop ludus and ludus-admin
	Run("systemctl stop ludus", false, true)
	Run("systemctl stop ludus-admin", false, true)

	// Backup, and extract files from this binary
	checkDirAndReplaceFiles()

	// Replace ludus service binary and chown/chmod correctly
	ludusServerBinaryPath := fmt.Sprintf("%s/ludus-server", ludusInstallPath)
	if fileExists(ludusServerBinaryPath) {
		err := os.Remove(ludusServerBinaryPath)
		if err != nil {
			log.Fatalf("Error removing ludus-server binary: %s\n", err.Error())
		}
	}
	copyThisBinaryToInstallPath()
	chownFileToUsername(ludusServerBinaryPath, "root")
	os.Chmod(ludusServerBinaryPath, 0711)

	ensurePocketBaseStoragePermissions()
	// Installs created before plugins moved to root-owned storage have a
	// ludus-owned plugin store, which makes the admin service refuse every
	// root-run plugin. Bootstrap only fixes it on first boot.
	if err := ensureRootPluginStore(filepath.Join(ludusInstallPath, "plugins")); err != nil {
		log.Printf("WARNING: could not make %s/plugins root-owned; root-run plugins will not start: %v", ludusInstallPath, err)
	}

	if !noAnsibleUpdate {
		err := migratePermissions() // Required for direct PVE downloads via packer
		if err != nil {
			log.Fatal(err)
		}
		if offlineDeps != "" {
			if err := updateControllerPython(ludusInstallPath); err != nil {
				log.Fatal(err)
			}
			if err := installAnsiblePayload(ludusInstallPath, offlineDeps); err != nil {
				log.Fatal(err)
			}
			// The kit installs offline templates, merged site defaults and
			// the Enterprise package before either service may start.
			return
		}
		err = checkAndUpdateDependencies()
		if err != nil {
			log.Fatal(err)
		}
		err = checkPackerPluginVersions()
		if err != nil {
			log.Fatal(err)
		}
		err = updateAnsibleRoles()
		if err != nil {
			log.Fatal(err)
		}
	}

	// Do not accept jobs while the controller or its shipped content is changing.
	// A failed dependency installation leaves services stopped and returns failure.
	Run("systemctl start ludus", false, true)
	time.Sleep(2 * time.Second) // Wait for ludus to start
	Run("systemctl start ludus-admin", false, true)

	fmt.Printf("Ludus updated to %s\n", LudusVersion)
}

func ensurePocketBaseStoragePermissions() {
	dataDir := config.DataDirectory
	if dataDir == "" {
		dataDir = fmt.Sprintf("%s/db", ludusInstallPath)
	}

	if err := os.MkdirAll(dataDir, 0755); err != nil {
		log.Printf("Failed to create PocketBase data directory: %v", err)
		return
	}

	if userExists("ludus") {
		chownDirToUsernameRecursive(dataDir, "ludus")
	}

	storageDir := filepath.Join(dataDir, "storage")
	if err := os.MkdirAll(storageDir, 0755); err != nil {
		log.Printf("Failed to create PocketBase storage directory: %v", err)
		return
	}

	if userExists("ludus") {
		chownDirToUsernameRecursive(storageDir, "ludus")
	}

	// Bundle and source-checkout roots are written by the ludus service at
	// runtime; create them now so the first request doesn't race with mkdir.
	for _, sub := range []string{"blueprints", "sources"} {
		dir := filepath.Join(ludusInstallPath, sub)
		if err := os.MkdirAll(dir, 0755); err != nil {
			log.Printf("Failed to create %s directory: %v", dir, err)
			continue
		}
		if userExists("ludus") {
			chownDirToUsernameRecursive(dir, "ludus")
		}
	}
}

// recursively extract an embed.FS directory to the ludus install path
// all files will be have 0644 permissions and all directories will have 0755 permissions
func extractDirectory(embeddedFS embed.FS, embeddedBaseDir, installPath string) {
	embeddedDirEntries, err := embeddedFS.ReadDir(embeddedBaseDir)
	if err != nil {
		log.Fatal(err.Error())
	}

	for _, embeddedDirEntry := range embeddedDirEntries {
		// log.Printf("Processing: %s Dir: %t\n", ansibleDirEntry.Name(), ansibleDirEntry.IsDir())
		if embeddedDirEntry.IsDir() { // Dir
			os.MkdirAll(fmt.Sprintf("%s/%s/%s", installPath, embeddedBaseDir, embeddedDirEntry.Name()), 0755)
			// It's recursion time! Extract this directory, and any directories inside of it
			extractDirectory(embeddedFS, fmt.Sprintf("%s/%s", embeddedBaseDir, embeddedDirEntry.Name()), installPath)
		} else { // File
			fileContent, err := embeddedFS.ReadFile(fmt.Sprintf("%s/%s", embeddedBaseDir, embeddedDirEntry.Name()))
			if err != nil {
				log.Fatal(err.Error())
			}

			filename := fmt.Sprintf("%s/%s/%s", installPath, embeddedBaseDir, embeddedDirEntry.Name())
			// Make sure the dir we are writing the file into exists
			fileDir := fmt.Sprintf("%s/%s", installPath, embeddedBaseDir)
			if _, err := os.Stat(fileDir); os.IsNotExist(err) {
				os.MkdirAll(fileDir, 0755)
			}
			if err := os.WriteFile(filename, fileContent, 0644); err != nil {
				log.Printf("error os.WriteFile error: %v", err)
				log.Fatal(err.Error())
			}
		}
	}
}

// Replace the Ansible payload, including release defaults. Read the old defaults
// before backup/extraction so comparison errors cannot silently discard them.
func replaceAnsibleFiles(installPath, timestamp string) error {
	filename := filepath.Join(installPath, "ansible/server-config.yml")
	var defaults []byte
	var changed bool
	st, err := os.Lstat(filename)
	if err == nil {
		if !st.Mode().IsRegular() {
			return fmt.Errorf("global Ansible defaults must be a regular file: %s", filename)
		}
		defaults, err = os.ReadFile(filename)
		if err != nil {
			return err
		}
		bundledDefaults, err := embeddedAnsbileDir.ReadFile("ansible/server-config.yml")
		if err != nil {
			return err
		}
		changed = !bytes.Equal(defaults, bundledDefaults)
	} else if !os.IsNotExist(err) {
		return err
	}
	backupDir("ansible", timestamp, installPath)
	extractDirectory(embeddedAnsbileDir, "ansible", installPath)
	if changed && offlineDeps == "" {
		backupFilename := filepath.Join(installPath, "previous-versions", timestamp, "ansible", "server-config.yml")
		log.Printf("WARNING: %s differs from the pre-update version and has been replaced with the defaults bundled in this release.", filename)
		log.Printf("Previous configuration: %s. To keep your customizations, review this backup and copy it back to %s.", backupFilename, filename)
	}
	return nil
}

// Check to make sure the ludus install directory exists
// then back it up and replace ansible, packer, and ci dirs
// with the embedded files
func checkDirAndReplaceFiles() {
	if !exists(ludusInstallPath) {
		log.Fatalf("%s does not exist, cannot extract files.", ludusInstallPath)
		return
	}

	// Use one backup generation for every versioned payload.
	timestamp := strconv.FormatInt(time.Now().UTC().UnixNano(), 10)

	// Backup packer if it exists
	backupDir("packer", timestamp, ludusInstallPath)

	// Backup ci if it exists
	backupDir("ci", timestamp, ludusInstallPath)

	// Copy the ludus-server binary to the timestamp dir
	if fileExists(fmt.Sprintf("%s/ludus-server", ludusInstallPath)) {
		Run(fmt.Sprintf("cp %s/ludus-server %s/previous-versions/%s/ludus-server", ludusInstallPath, ludusInstallPath, timestamp), false, true)
	}

	log.Printf("Extracting ludus to %s...\n", ludusInstallPath)
	if err := replaceAnsibleFiles(ludusInstallPath, timestamp); err != nil {
		log.Fatalf("Replace Ansible payload: %v", err)
	}

	// dynamic-inventory has to be executable or it will not work!
	if err := os.Chmod(ludusInstallPath+"/ansible/range-management/dynamic-inventory", 0770); err != nil {
		log.Fatalf("Error making dynamic-inventory executable: %s\n", err.Error())
	}

	if userExists("ludus") {
		Run(fmt.Sprintf("chown -R ludus:ludus %s/ansible", ludusInstallPath), false, true)
	}

	extractDirectory(embeddedPackerDir, "packer", ludusInstallPath)
	if err := preserveInjectedCA(); err != nil {
		log.Fatalf("Restore injected CA to packer HTTP seeds: %v", err)
	}
	if userExists("ludus") {
		Run(fmt.Sprintf("chown -R ludus:ludus %s/packer", ludusInstallPath), false, true)
	}

	// Extract the CI directory. All files will be owned by root
	// The ci setup play will handle permission changes after creating the user
	// and if the gitlab-runner users exists, we will chown the ci directory below
	extractDirectory(embeddedCIDir, "ci", ludusInstallPath)
	// Make all the CI scripts executable
	Run(fmt.Sprintf("chmod +x %s/ci/*.sh", ludusInstallPath), false, true)

	if userExists("gitlab-runner") {
		// If this server has been set up for CI work previously, restore the API key for the CI user
		if fileExists(fmt.Sprintf("%s/previous-versions/%s/ci/.apikey", ludusInstallPath, timestamp)) {
			copy(fmt.Sprintf("%s/previous-versions/%s/ci/.apikey", ludusInstallPath, timestamp), fmt.Sprintf("%s/ci/.apikey", ludusInstallPath))
		}
		// Copy the .gitlab-runner-password file back into ci if it existed
		gitlabRunnerPasswordPath := fmt.Sprintf("%s/previous-versions/%s/ci/.gitlab-runner-password", ludusInstallPath, timestamp)
		if fileExists(gitlabRunnerPasswordPath) {
			bytesRead, err := os.ReadFile(gitlabRunnerPasswordPath)

			if err != nil {
				log.Fatal(err)
			}
			destinationPath := fmt.Sprintf("%s/ci/.gitlab-runner-password", ludusInstallPath)

			err = os.WriteFile(destinationPath, bytesRead, 0600)

			if err != nil {
				log.Fatal(err)
			}

			chownFileToUsername(destinationPath, "gitlab-runner")

		}
		// Chown the entire ci path to gitlab-runner
		Run(fmt.Sprintf("chown -R gitlab-runner:gitlab-runner %s/ci", ludusInstallPath), false, true)
	}

	log.Println("Ludus files extracted successfully")
}

func copyThisBinaryToInstallPath() {
	// Get the path of the currently running binary
	exePath, err := os.Executable()
	if err != nil {
		log.Fatal(err)
	}

	// Open the source file
	srcFile, err := os.Open(exePath)
	if err != nil {
		log.Fatal(err)
	}
	defer srcFile.Close()

	// Create the destination file
	destPath := filepath.Join(ludusInstallPath, "ludus-server")
	destFile, err := os.Create(destPath)
	if err != nil {
		log.Fatal(err)
	}
	defer destFile.Close()

	// Copy the contents from the source to the destination
	_, err = io.Copy(destFile, srcFile)
	if err != nil {
		log.Fatal(err)
	}
}

func backupDir(srcDir, timestamp, installPath string) {

	// Make the previous-versions dir if it doesn't exist
	previousVersionDir := fmt.Sprintf("%s/previous-versions", installPath)
	if !exists(previousVersionDir) {
		os.MkdirAll(previousVersionDir, 0755)
	}

	// Make the timestamp dir if it doesn't exist
	timestampDir := fmt.Sprintf("%s/%s", previousVersionDir, timestamp)
	if !exists(timestampDir) {
		os.MkdirAll(timestampDir, 0755)
	}

	srcDirPath := fmt.Sprintf("%s/%s", installPath, srcDir)

	if exists(srcDirPath) {
		// Why is it 130 lines of go to copy a directory recursively? This will only ever run on Debian, so shell it out
		Run(fmt.Sprintf("cp -r %s %s/%s", srcDirPath, timestampDir, srcDir), false, true)
		log.Printf("Backed up %s to %s/%s\n", srcDirPath, timestampDir, srcDir)
		// Remove the dir
		err := os.RemoveAll(srcDirPath)
		if err != nil {
			log.Fatal(err)
		}
	}
}

func refuseLegacyHostUpdate() error {
	if _, err := os.Stat(bootstrapMarker); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	if _, err := exec.LookPath("pveversion"); err == nil {
		return errors.New("this is a legacy host installation; --update cannot replace it with an LXC binary. Run ludus-installer --migrate-host instead (services were not stopped)")
	}
	return nil
}

// The CA is injected outside the embedded packer payload. Re-seed every HTTP
// seed directory after replacing packer during an ordinary appliance update.
func preserveInjectedCA() error {
	const source = "/usr/local/share/ca-certificates/ludus-injected-ca.crt"
	in, err := os.Open(source)
	if os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	defer in.Close()
	return filepath.Walk("/opt/ludus/packer", func(filename string, st os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if !st.IsDir() || st.Name() != "http" {
			return nil
		}
		dst := filepath.Join(filename, "ludus-injected-ca.crt")
		if err := os.Remove(dst); err != nil && !os.IsNotExist(err) {
			return err
		}
		if _, err := in.Seek(0, io.SeekStart); err != nil {
			return err
		}
		out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
		if err != nil {
			return err
		}
		if err := out.Chmod(0644); err != nil {
			out.Close()
			return err
		}
		_, copyErr := io.Copy(out, in)
		if copyErr == nil {
			copyErr = out.Sync()
		}
		closeErr := out.Close()
		if err := errors.Join(copyErr, closeErr); err != nil {
			return err
		}
		return filepath.SkipDir
	})
}
