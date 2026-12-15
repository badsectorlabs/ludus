package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// The update kit runs this inside the existing LXC, in its private staging
// directory. Nothing in the live installation is changed during preflight.
func prepareOfflineUpdate() error {
	const root = "/opt/ludus"
	if os.Geteuid() != 0 || !fileExists(migrationBootstrapMarker) {
		return errors.New("offline update requires root inside a bootstrapped Ludus LXC")
	}
	config, err := migrationReadYAML(root + "/config.yml")
	if err != nil {
		return err
	}
	if config["airgapped_install"] != true || !fileExists(root+"/license.lic") {
		return errors.New("expected an air-gapped installation with a local Enterprise license")
	}
	port, err := migrationPort(config, "port", 8080)
	if err != nil {
		return err
	}
	admin, err := migrationPort(config, "admin_port", 8081)
	if err != nil {
		return err
	}
	if err := os.Mkdir("site", 0700); err != nil {
		return err
	}
	if err := stageUpdateDefaults(root, "site", "server-config.yml"); err != nil {
		return err
	}
	if err := stageUpdatePlugin("site", "ludus-enterprise.zip"); err != nil {
		return err
	}
	return atomicWriteFile("site/ports", []byte(fmt.Sprintf("%d %d\n", port, admin)), 0600)
}

func stageUpdatePlugin(stage, bundled string) error {
	archive, manifest, err := readPluginPackage(bundled, enterprisePluginID)
	if err != nil {
		return err
	}
	defer archive.Close()
	dir := filepath.Join(stage, enterprisePluginID)
	for _, file := range archive.File {
		target := filepath.Join(dir, file.Name)
		if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
			return err
		}
		if err := extractZipEntry(file, target); err != nil {
			return err
		}
		if err := os.Chmod(target, pluginPackageModes[file.Name]); err != nil {
			return err
		}
	}
	approval, err := licensedApproval(manifest, filepath.Join(dir, manifest.Executable))
	if err != nil {
		return err
	}
	return atomicWriteFile(filepath.Join(dir, pluginApprovalFile), approval, 0644)
}

func stageUpdateDefaults(root, stage, bundled string) error {
	defaults := filepath.Join(root, "ansible/server-config.yml")
	st, err := os.Lstat(defaults)
	if err != nil || !st.Mode().IsRegular() {
		return fmt.Errorf("expected a regular file at %s", defaults)
	}
	template, err := migrationRouterTemplate(defaults, filepath.Join(root, "ansible/range-management/ludus.yml"))
	if err != nil {
		return err
	}
	if template == "" {
		return errors.New("set default_router_template_name in ansible/server-config.yml before updating")
	}
	dir := filepath.Join(stage, "opt/ludus/ansible")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	if err := copyFile(defaults, filepath.Join(dir, "server-config.yml"), 0600); err != nil {
		return err
	}
	if err := migrationPreserveRouterDefault(stage, template); err != nil {
		return err
	}
	return migrationAddReleaseVariables(stage, bundled)
}
