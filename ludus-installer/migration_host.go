package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/denisbrodbeck/machineid"
)

const migrationInstalledBinary = "/usr/local/libexec/ludus-installer"
const migrationForwardUnit = "/etc/systemd/system/ludus-lxc-forwarding.service"
const migrationGuestBinary = "/opt/ludus/install/ludus-installer"

// migrationGuestScratch holds state archives and staging inside the LXC. Its
// /tmp is a tmpfs counted against the container's memory limit.
const migrationGuestScratch = "/var/tmp"

const (
	migrationGuestState      = migrationGuestScratch + "/ludus-import.tar"
	migrationGuestFinalState = migrationGuestScratch + "/ludus-final-state.tar"
)

// Legacy Enterprise installed Anti-Sandbox as a Go plugin of the admin service.
const migrationLegacyAntisandbox = "/opt/ludus/plugins/enterprise/admin/ludus-antisandbox.so"

type Migration struct {
	Options         *Options                      `json:"-"`
	Directory       string                        `json:"directory"`
	Info            migrationManifest             `json:"info"`
	Network         migrationNetworkPlan          `json:"network"`
	OriginalSDN     map[string]migrationSavedFile `json:"original_sdn"`
	StagedSDN       map[string]migrationSavedFile `json:"staged_sdn"`
	Prepared        bool                          `json:"prepared"`
	Mutated         bool                          `json:"mutated"`
	SDNChanged      bool                          `json:"sdn_changed"`
	CutoverStarted  bool                          `json:"cutover_started"`
	ServicesChanged bool                          `json:"services_changed"`
	CandidateVMID   int                           `json:"candidate_vmid"`
	ChangedNICs     map[int]bool                  `json:"changed_nics"`
	OwnedRules      []migrationFirewallRule       `json:"owned_rules"`
	NetworkWrites   migrationNetworkWriteJournal  `json:"network_writes"`
	UnitOwned       bool                          `json:"unit_owned"`
	Committed       bool                          `json:"committed"`
	Fingerprint     string                        `json:"fingerprint"`
	Helpers         map[string]string             `json:"helpers"`
	BridgePID       int                           `json:"bridge_pid"`
	BridgeRules     []migrationFirewallRule       `json:"bridge_rules"`
	lock            *os.File
	bridgeProcess   *os.Process
	// The appliance cannot run legacy Go plugins; DownloadPlugins fetches
	// their packages with the confirmed license key.
	downloadEnterprise  bool
	downloadAntisandbox bool
	// Facts for the change list the administrator confirms.
	hasConntrack, releasesLicense bool
}

func planMigration(ctx context.Context, opts *Options) (*Migration, error) {
	if !fileExists("/opt/ludus/config.yml") || fileExists("/opt/ludus/install/.bootstrap-complete") {
		return nil, errors.New("--migrate-host requires an existing host-installed Ludus instance")
	}
	if opts.ImportDB != "" {
		return nil, errors.New("do not combine --migrate-host and --import-db")
	}
	for _, name := range []string{"pvesh", "pvesm", "qm", "pct", "ip", "perl", "iptables", "iptables-save", "iptables-restore", "systemctl", "ssh", "pgrep"} {
		if _, err := exec.LookPath(name); err != nil {
			return nil, fmt.Errorf("migration requires %s", name)
		}
	}
	if err := migrationCheckSDNPending(ctx); err != nil {
		return nil, err
	}
	if opts.SkipChecks {
		logWarning("Skipping the range VM configuration and NIC attachment checks (--skip-checks)")
		logStep("Validating the Ludus database")
	} else {
		logStep("Validating the Ludus database and the Proxmox configuration of each range VM")
	}
	var info migrationManifest
	if err := migrationResyncing(ctx, func() (err error) {
		info, err = migrationCollect("", false, !opts.SkipChecks)
		return err
	}); err != nil {
		return nil, err
	}
	// Staging copies these files only after creating the LXC.
	if err := migrationCheckLinks(migrationStaticRoots()); err != nil {
		return nil, err
	}
	legacyKey, err := migrationLegacyLicenseKey()
	if err != nil {
		return nil, err
	}
	// --license replaces the legacy key; otherwise the form starts with it.
	if !opts.Provided["license"] {
		opts.License = legacyKey
	}
	downloadEnterprise := info.RequiresPlugin && opts.EnterprisePlugin == ""
	if downloadEnterprise && migrationDownloadKey(opts) == "" {
		return nil, errors.New("this install requires the Enterprise plugin package (--enterprise-plugin ZIP); the old Go plugin cannot be reused, and the package cannot be downloaded offline or without a license key")
	}
	logStep("Reading the network configuration of every Proxmox node and VM")
	network, err := inspectMigrationNetwork(ctx, opts, info)
	if err != nil {
		return nil, err
	}
	sdn, err := migrationReadDirectory("/etc/pve/sdn", false)
	if err != nil {
		return nil, err
	}
	_, conntrackErr := exec.LookPath("conntrack")
	m := &Migration{Options: opts, Info: info, Network: network, OriginalSDN: sdn, ChangedNICs: map[int]bool{}, Helpers: map[string]string{},
		downloadEnterprise: downloadEnterprise, downloadAntisandbox: fileExists(migrationLegacyAntisandbox),
		hasConntrack: conntrackErr == nil, releasesLicense: legacyKey != "community" && !fileExists("/opt/ludus/license.lic")}
	if opts.WireGuardEndpoint == "" {
		opts.WireGuardEndpoint = info.WireguardEndpoint
	}
	opts.WireGuardPort = info.WireguardPort
	opts.APIPort = info.Port
	opts.AdminPort = info.AdminPort
	if opts.VMStorage == "" {
		opts.VMStorage = info.ProxmoxVMStoragePool
	}
	if opts.VMStorageFormat == "" {
		opts.VMStorageFormat = info.ProxmoxVMStorageFormat
	}
	if opts.ISOStorage == "" {
		opts.ISOStorage = info.ProxmoxISOStoragePool
	}
	opts.NATIP = "192.0.2.254"
	opts.NATGateway = network.NATGateway
	opts.SDNZone = network.Zone
	opts.HostManagedNetwork = true
	opts.Bridge = network.Bridge
	opts.IP = network.IP
	opts.Gateway = network.Gateway
	return m, nil
}

// migrationLegacyLicenseKey returns the legacy configuration's license key, or
// "community" when it has none.
func migrationLegacyLicenseKey() (string, error) {
	values, err := migrationReadYAML("/opt/ludus/config.yml")
	if err != nil {
		return "", err
	}
	key, err := migrationString(values, "license_key", "")
	if err != nil {
		return "", err
	}
	if key == "" {
		return "community", nil
	}
	return key, nil
}

// migrationReleaseActivation frees this host's license activation. The legacy
// server activated the host as a machine of its license; the LXC is a new
// machine, which a one-machine license refuses while the host holds the slot.
// It runs after commit, once the host services are disabled for good, and
// restarts the LXC services so they activate now. Failures only warn: the
// migration is complete, and the warning says how to finish by hand.
func migrationReleaseActivation(ctx context.Context, opts *Options) {
	key, err := migrationLegacyLicenseKey()
	// A license file validates offline: no machine was activated for it.
	if err != nil || key == "community" || fileExists("/opt/ludus/license.lic") {
		return
	}
	restart := fmt.Sprintf("pct exec %d -- systemctl restart ludus-admin ludus", opts.VMID)
	fingerprint, err := machineid.ProtectedID(keygenProductLudus)
	if err != nil {
		logWarning("Could not read this host's machine ID to release its license activation (%v). If the LXC reports \"Machine limit has been exceeded\", deactivate this host's machine for the license, then run: %s", err, restart)
		return
	}
	if opts.Offline {
		logWarning("This host's license activation was not released offline. If the LXC reports \"Machine limit has been exceeded\", deactivate machine %s for the license, then run: %s", fingerprint, restart)
		return
	}
	logStep("Releasing this host's license activation for the LXC")
	released, err := newPluginReleases(key, opts.Version).deactivateMachine(ctx, &http.Client{Timeout: time.Minute}, fingerprint)
	if err != nil {
		logWarning("Could not release this host's license activation: %v. If the LXC reports \"Machine limit has been exceeded\", deactivate machine %s for the license, then run: %s", err, fingerprint, restart)
		return
	}
	// The LXC activates on start; restart it only for the license freed.
	if !released || opts.License != key {
		return
	}
	if err = guestRun(ctx, opts.VMID, "systemctl", "restart", "ludus-admin", "ludus"); err == nil {
		err = waitGuestHealthy(ctx, opts)
	}
	if err != nil {
		logWarning("Released this host's license activation, but the LXC services did not restart cleanly: %v. Run: %s", err, restart)
	}
}

// migrationDownloadKey returns the license key that authorizes plugin
// downloads, "" when there is none or the migration is offline.
func migrationDownloadKey(opts *Options) string {
	if opts.Offline || opts.License == "community" {
		return ""
	}
	return opts.License
}

// DownloadPlugins downloads the packages that replace the legacy Go plugins.
// Enterprise is required for the state import. Anti-Sandbox can be installed
// from the official plugins after migration, so failing to get it only warns.
func (m *Migration) DownloadPlugins(ctx context.Context, artifacts *installArtifacts) error {
	key := migrationDownloadKey(m.Options)
	releases := newPluginReleases(key, m.Options.Version)
	if m.downloadEnterprise {
		if key == "" {
			return errors.New("the Enterprise plugin package cannot be downloaded offline or without a license key; supply --enterprise-plugin ZIP")
		}
		logStep("Downloading the Enterprise plugin package")
		filename := filepath.Join(artifacts.directory, enterprisePluginID+".zip")
		if err := releases.download(ctx, enterprisePlugin, filename); err != nil {
			return fmt.Errorf("download the Enterprise plugin package (or supply --enterprise-plugin ZIP): %w", err)
		}
		artifacts.enterprise = filename
	}
	if !m.downloadAntisandbox {
		return nil
	}
	const later = "install it from Resources → Plugins → Add plugin → Official after migration"
	if key == "" {
		logWarning("The Anti-Sandbox plugin cannot be downloaded offline or without a license key; %s", later)
		return nil
	}
	logStep("Downloading the Anti-Sandbox plugin package")
	filename := filepath.Join(artifacts.directory, antisandboxPluginID+".zip")
	if err := releases.download(ctx, antisandboxPlugin, filename); err != nil {
		logWarning("Could not download the Anti-Sandbox plugin package (%v); %s", err, later)
		return nil
	}
	artifacts.antisandbox = filename
	return nil
}

// The legacy server refreshes a range from Proxmox within about ten seconds.
var migrationResyncClient = &http.Client{Timeout: 2 * time.Minute, Transport: localStatusClient.Transport, CheckRedirect: localStatusClient.CheckRedirect}

// migrationResyncing runs collect against the live legacy server. When collect
// finds duplicate VM rows, it lists every range through the legacy API, which
// rebuilds each range's rows from Proxmox, and runs collect once more.
func migrationResyncing(ctx context.Context, collect func() error) error {
	err := collect()
	var duplicate *migrationDuplicateVMError
	if !errors.As(err, &duplicate) {
		return err
	}
	logWarning("The Ludus database lists VMID %d more than once (range %s); listing every range to resync it, then retrying", duplicate.VMID, duplicate.RangeID)
	if err := migrationResyncRanges(ctx, duplicate.Ranges); err != nil {
		return fmt.Errorf("resync the Ludus database: %w", err)
	}
	return collect()
}

// migrationResyncRanges lists each range as ROOT on the legacy API port, as
// `ludus -r RANGE list` does. A range that cannot be listed only warns: the
// next collection decides whether the database is consistent.
func migrationResyncRanges(ctx context.Context, ranges []migrationRange) error {
	config, err := os.ReadFile("/opt/ludus/config.yml")
	if err != nil {
		return err
	}
	port, _, err := statusPorts(config)
	if err != nil {
		return err
	}
	key, err := os.ReadFile(statusInstallDir + "/root-api-key")
	if err != nil {
		return err
	}
	// The legacy server refreshes at most one range per request.
	for _, r := range ranges {
		logStep("Listing range %s to resync the Ludus database", r.ID)
		if _, err := localAPIRequest(ctx, migrationResyncClient, port, "/api/v2/range?"+url.Values{"rangeID": {r.ID}}.Encode(), strings.TrimSpace(string(key))); err != nil {
			logWarning("Could not list range %s: %v", r.ID, err)
		}
	}
	return nil
}
func migrationCheckSDNPending(ctx context.Context) error {
	// Vendor introspection is necessary: pending SDN is parsed state, not *.new files.
	const program = `use strict; use warnings;
 die "SDN configuration is locked by another operation\n" if -e '/etc/pve/sdn/.lock';
 PVE::Cluster::cfs_update(1);
 my $running=PVE::Network::SDN::running_config();
 my $configs={zones=>PVE::Network::SDN::Zones::config(),vnets=>PVE::Network::SDN::Vnets::config(),subnets=>PVE::Network::SDN::Subnets::config(),controllers=>PVE::Network::SDN::Controllers::config()};
 for my $extra (['fabrics','Fabrics'],['route-maps','RouteMaps'],['prefix-lists','PrefixLists']) {my ($type,$module)=@$extra;my $config=('PVE::Network::SDN::'.$module)->can('config');$configs->{$type}={ids=>$config->()->to_sections()} if $config;}
 for my $type (keys %$configs) {my $pending=PVE::Network::SDN::pending_config($running,$configs->{$type},$type);for my $object (values %{$pending->{ids}}) {die "SDN has pending changes; apply or revert them before migrating\n" if exists($object->{pending}) || exists($object->{state});}}`
	return commandInput(ctx, []byte(program), "perl", "-MPVE::Network::SDN", "-")
}
func migrationReadFile(path string) (migrationSavedFile, error) {
	s := migrationSavedFile{}
	info, err := os.Lstat(path)
	if err != nil {
		return s, err
	}
	if !info.Mode().IsRegular() {
		return s, fmt.Errorf("cannot snapshot non-regular file %s", path)
	}
	s.Mode = uint32(info.Mode().Perm())
	s.Data, err = os.ReadFile(path)
	return s, err
}
func migrationReadDirectory(path string, cfgOnly bool) (map[string]migrationSavedFile, error) {
	files := map[string]migrationSavedFile{}
	entries, err := os.ReadDir(path)
	if errors.Is(err, os.ErrNotExist) {
		return files, nil
	}
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		if entry.IsDir() || entry.Name() == ".lock" || (cfgOnly && !strings.HasSuffix(entry.Name(), ".cfg")) {
			continue
		}
		file, err := migrationReadFile(filepath.Join(path, entry.Name()))
		if err != nil {
			return nil, err
		}
		files[entry.Name()] = file
	}
	return files, nil
}
func (m *Migration) save() error {
	if m.Directory == "" {
		return errors.New("migration has no rollback directory")
	}
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return atomicWriteFile(filepath.Join(m.Directory, "migration.json"), data, 0600)
}
func migrationStableInfo(a, b migrationManifest) bool {
	return a.DataDirectory == b.DataDirectory && a.Port == b.Port && a.AdminPort == b.AdminPort && a.ExposeAdminPort == b.ExposeAdminPort && a.WireguardPort == b.WireguardPort && a.WireguardEndpoint == b.WireguardEndpoint && reflect.DeepEqual(a.Ranges, b.Ranges) && reflect.DeepEqual(a.Inventory, b.Inventory)
}
func migrationSDNConfigOnly(files map[string]migrationSavedFile) map[string]migrationSavedFile {
	result := map[string]migrationSavedFile{}
	for name, item := range files {
		if strings.HasSuffix(name, ".cfg") {
			result[name] = item
		}
	}
	return result
}
func (m *Migration) Prepare(ctx context.Context) error {
	if m.Prepared {
		return errors.New("migration already prepared")
	}
	if _, err := exec.LookPath("conntrack"); err != nil && !m.Options.NoWireGuardForward {
		return errors.New("migration WireGuard forwarding requires conntrack")
	}
	logStep("Re-checking the Ludus installation and Proxmox network before changing the host")
	lock, err := migrationAcquireLock()
	if err != nil {
		return err
	}
	m.lock = lock
	if err = migrationCheckSDNPending(ctx); err != nil {
		return err
	}
	var current migrationManifest
	if err = migrationResyncing(ctx, func() (err error) {
		current, err = migrationCollect("", false, !m.Options.SkipChecks)
		return err
	}); err != nil {
		return err
	}
	if !migrationStableInfo(m.Info, current) {
		return errors.New("installation changed during preflight; retry migration in a maintenance window")
	}
	// Re-plan against the form's current network selection, but retain an automatic bridge's ownership.
	selected := *m.Options
	if m.Network.AutoManagement && selected.Bridge == m.Network.Bridge && selected.IP == m.Network.IP && selected.Gateway == m.Network.Gateway {
		selected.Bridge = ""
		selected.IP = ""
		selected.Gateway = ""
	}
	network, err := inspectMigrationNetwork(ctx, &selected, current)
	if err != nil {
		return err
	}
	if network.Bridge != m.Options.Bridge || network.IP != m.Options.IP || network.Gateway != m.Options.Gateway {
		return errors.New("management network allocation changed after confirmation; retry planning")
	}
	if !reflect.DeepEqual(network.Nodes, m.Network.Nodes) {
		return errors.New("cluster membership changed during preflight")
	}
	for name, saved := range m.Network.Snapshots {
		if !reflect.DeepEqual(saved.Files, network.Snapshots[name].Files) {
			return fmt.Errorf("node network configuration changed during preflight: %s", name)
		}
	}
	sdn, err := migrationReadDirectory("/etc/pve/sdn", false)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(migrationSDNConfigOnly(sdn), migrationSDNConfigOnly(m.OriginalSDN)) {
		return errors.New("SDN configuration changed during preflight")
	}
	m.Network = network
	m.OriginalSDN = sdn
	m.StagedSDN = migrationSDNConfigOnly(sdn)
	if err = os.MkdirAll("/var/lib/ludus-migration", 0700); err != nil {
		return err
	}
	m.Directory, err = os.MkdirTemp("/var/lib/ludus-migration", "upgrade.")
	if err != nil {
		return err
	}
	m.Prepared = true
	if err = m.save(); err != nil {
		return err
	}
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	if err = copyFile(executable, filepath.Join(m.Directory, "ludus-installer"), 0700); err != nil {
		return err
	}
	// Remote executable staging is deliberately after confirmation and lock acquisition.
	for _, node := range network.Nodes {
		n := migrationNodeIO{node}
		helper := filepath.Join(m.Directory, "ludus-installer")
		if !node.Local {
			// Proxmox mounts /run noexec; stage the helper beside the local
			// copy's filesystem, in a root-only directory removed afterwards.
			if err := n.run(ctx, "install", "-d", "-m", "0700", "/var/lib/ludus-migration"); err != nil {
				return err
			}
			out, err := n.command(ctx, nil, "mktemp", "-d", "/var/lib/ludus-migration/peer.XXXXXXXX")
			if err != nil {
				return err
			}
			helper = filepath.Join(strings.TrimSpace(string(out)), "ludus-installer")
			m.Helpers[node.Name] = helper
			if err = m.save(); err != nil {
				return err
			}
			if err = n.copyExecutable(ctx, executable, helper); err != nil {
				return err
			}
		} else {
			m.Helpers[node.Name] = helper
		}
		if n.exists(ctx, filepath.Join("/sys/class/net", network.NATBridge)) {
			if node.Local {
				err = migrationProbeAddress(ctx, network.NATBridge, network.NATGateway)
			} else {
				err = n.run(ctx, helper, "--migration-probe", network.NATBridge, network.NATGateway)
			}
			if err != nil {
				return err
			}
		}
	}
	m.Mutated = true
	if err = m.save(); err != nil {
		return err
	}
	if network.AutoManagement {
		n := migrationNodeIO{ClusterNode{Name: network.Owner, Local: true}}
		path := "/etc/network/interfaces.d/ludus-migration"
		text := fmt.Sprintf("auto %s\niface %s inet static\n\taddress %s/30\n\tbridge-ports none\n\tbridge-stp off\n\tbridge-fd 0\n", network.Bridge, network.Bridge, network.Gateway)
		if err = m.writeNodeFile(ctx, n, path, []byte(text), 0644); err != nil {
			return err
		}
		if err = m.ensureNodeInclude(ctx, n); err != nil {
			return err
		}
		if err = n.run(ctx, "ifup", network.Bridge); err != nil {
			return err
		}
	}
	return m.save()
}
func (m *Migration) OwnCandidate(vmid int) error {
	if !m.Prepared || vmid < 100 || m.CandidateVMID != 0 {
		return errors.New("invalid migration candidate ownership transition")
	}
	m.CandidateVMID = vmid
	return m.save()
}
func (m *Migration) CandidateDescription() string { return "Ludus migration candidate " + m.Directory }
func (m *Migration) guest(ctx context.Context, args ...string) error {
	if m.CandidateVMID == 0 {
		return errors.New("migration does not own a candidate")
	}
	argv := append([]string{"exec", strconv.Itoa(m.CandidateVMID), "--"}, args...)
	return commandRun(ctx, "pct", argv...)
}
func (m *Migration) push(ctx context.Context, source, destination string, mode os.FileMode) error {
	return commandRun(ctx, "pct", "push", strconv.Itoa(m.CandidateVMID), source, destination, "--perms", fmt.Sprintf("%04o", mode.Perm()), "--user", "0", "--group", "0")
}

// migrationStaticRoots are the exported Ludus files outside the database.
func migrationStaticRoots() []string {
	var roots []string
	for _, name := range []string{"ranges", "users", "templates", "resources", "blueprints", "sources", "tls", "license.lic", "cert.pem", "key.pem", "config.yml", "install/root-api-key", "ansible/server-config.yml"} {
		roots = append(roots, filepath.Join("/opt/ludus", name))
	}
	for _, name := range []string{".ssh", ".gitconfig", ".git-credentials"} {
		roots = append(roots, filepath.Join("/home/ludus", name))
	}
	return roots
}
func migrationStaticFingerprint() (string, error) {
	return migrationFingerprintPaths(migrationStaticRoots())
}
func migrationFingerprintPaths(roots []string) (string, error) {
	h := sha256.New()
	if err := migrationWalkExport(roots, h); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// migrationCheckLinks reports every symbolic link under roots that the export
// cannot copy, before the migration changes anything.
func migrationCheckLinks(roots []string) error {
	return migrationWalkExport(roots, nil)
}

// migrationWalkExport walks roots like migrationCopyTree, writing each
// exported referent under its logical name to h when h is set. It visits
// everything and then reports all links the export cannot copy together.
func migrationWalkExport(roots []string, h io.Writer) error {
	var problems []string
	for _, root := range roots {
		_, err := os.Lstat(root)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		resolvedRoot, problem, err := migrationResolveLink(root, "")
		if err != nil {
			return err
		}
		if problem != "" {
			problems = append(problems, problem)
			continue
		}
		// Match migrationCopyTree: fingerprint exported referents under their
		// logical names, including symlinked roots, without escaping the tree.
		ancestors := map[string]bool{}
		var visit func(string, string) error
		visit = func(from, logical string) error {
			if migrationSkipISO(from) {
				return nil
			}
			resolved, problem, err := migrationResolveLink(from, resolvedRoot)
			if err != nil {
				return err
			}
			if problem != "" {
				problems = append(problems, problem)
				return nil
			}
			st, err := os.Stat(resolved)
			if err != nil {
				return err
			}
			if st.IsDir() {
				if ancestors[resolved] {
					problems = append(problems, migrationCycleProblem(from))
					return nil
				}
				ancestors[resolved] = true
				defer delete(ancestors, resolved)
				if h != nil {
					fmt.Fprintf(h, "%s\x00directory\x00%d\x00", logical, st.Mode().Perm())
				}
				entries, err := os.ReadDir(resolved)
				if err != nil {
					return err
				}
				for _, entry := range entries {
					if err := visit(filepath.Join(resolved, entry.Name()), filepath.Join(logical, entry.Name())); err != nil {
						return err
					}
				}
				return nil
			}
			if migrationSkipISO(resolved) {
				return nil
			}
			if st.Mode()&os.ModeSocket != 0 && strings.Contains(from, "/.ansible/cp/") {
				return nil
			}
			if !st.Mode().IsRegular() {
				return fmt.Errorf("unsupported migration file type: %s", from)
			}
			if h == nil {
				return nil
			}
			fmt.Fprintf(h, "%s\x00file\x00%d\x00%d\x00", logical, st.Mode().Perm(), st.Size())
			file, err := os.Open(resolved)
			if err != nil {
				return err
			}
			_, copyErr := io.Copy(h, file)
			return errors.Join(copyErr, file.Close())
		}
		if err := visit(root, root); err != nil {
			return err
		}
	}
	if len(problems) > 0 {
		return &migrationLinkError{problems}
	}
	return nil
}
func (m *Migration) StageCandidateState(ctx context.Context) error {
	before, err := migrationStaticFingerprint()
	if err != nil {
		return err
	}
	logStep("Exporting the Ludus state")
	archive := filepath.Join(m.Directory, "state.tar")
	if err = migrationResyncing(ctx, func() error { return exportMigrationState(archive, false, true, !m.Options.SkipChecks) }); err != nil {
		return err
	}
	after, err := migrationStaticFingerprint()
	if err != nil {
		return err
	}
	if before != after {
		return errors.New("Ludus files changed while candidate state was staged; retry after the active command finishes")
	}
	m.Fingerprint = after
	if err = m.save(); err != nil {
		return err
	}
	if err = m.guest(ctx, "systemctl", "stop", "ludus-admin", "ludus"); err != nil {
		return err
	}
	if err = m.push(ctx, filepath.Join(m.Directory, "ludus-installer"), migrationGuestBinary, 0700); err != nil {
		return err
	}
	if err = m.guest(ctx, "mv", "/opt/ludus/install/.bootstrap-complete", "/run/ludus-staged-bootstrap-complete"); err != nil {
		return err
	}
	if err = m.push(ctx, archive, migrationGuestState, 0600); err != nil {
		return err
	}
	logStep("Importing the Ludus state into the LXC")
	if err = m.guest(ctx, migrationGuestBinary, "--import-state", migrationGuestState); err != nil {
		return err
	}
	if err = m.guest(ctx, "rm", migrationGuestState); err != nil {
		return err
	}
	if err = m.guest(ctx, "mv", "/run/ludus-staged-bootstrap-complete", "/opt/ludus/install/.bootstrap-complete"); err != nil {
		return err
	}
	var routes strings.Builder
	routes.WriteString("#!/bin/sh\n")
	for _, r := range m.Network.Ranges {
		fmt.Fprintf(&routes, "# LUDUS MANAGED BLOCK FOR RANGE %d BEGIN\nif [ \"$IFACE\" = \"eth1\" ]; then\n\tip route replace 10.%d.0.0/16 via 192.0.2.%d\nfi\n# LUDUS MANAGED BLOCK FOR RANGE %d END\n", r.Number, r.Number, 100+r.Number, r.Number)
	}
	path := filepath.Join(m.Directory, "ludus-routes")
	if err = atomicWriteFile(path, []byte(routes.String()), 0755); err != nil {
		return err
	}
	if err = m.push(ctx, path, "/etc/network/if-up.d/ludus-routes", 0755); err != nil {
		return err
	}
	return m.guest(ctx, "env", "IFACE=eth1", "/etc/network/if-up.d/ludus-routes")
}
func (m *Migration) Cutover(ctx context.Context) error {
	logStep("Switching over to the LXC; new API connections wait until it is ready")
	if err := migrationCheckSDNPending(ctx); err != nil {
		return err
	}
	currentSDN, err := migrationReadDirectory("/etc/pve/sdn", true)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(currentSDN, m.StagedSDN) {
		return errors.New("SDN configuration changed during staging")
	}
	nodes, err := migrationClusterNodes(ctx)
	if err != nil {
		return err
	}
	for i := range nodes {
		nodes[i].Local = nodes[i].Name == m.Network.Owner
	}
	if !reflect.DeepEqual(nodes, m.Network.Nodes) {
		return errors.New("cluster membership changed during migration")
	}
	for _, node := range m.Network.Nodes {
		current, err := migrationSnapshot(ctx, migrationNodeIO{node}, true)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(current.Files, m.Network.StagedFiles[node.Name]) {
			return fmt.Errorf("node network configuration changed during staging: %s", node.Name)
		}
	}
	if err = m.guest(ctx, "systemctl", "stop", "ludus-admin", "ludus"); err != nil {
		return err
	}
	if err = m.startAPIBridge(ctx); err != nil {
		return err
	}
	m.ServicesChanged = true
	if err = m.save(); err != nil {
		return err
	}
	if err = commandRun(ctx, "systemctl", "stop", "ludus", "ludus-admin"); err != nil {
		return err
	}
	current, err := migrationCollect("", false, !m.Options.SkipChecks)
	if err != nil {
		return err
	}
	if !migrationStableInfo(m.Info, current) {
		return errors.New("installation changed during preflight; retry migration in a maintenance window")
	}
	fingerprint, err := migrationStaticFingerprint()
	if err != nil {
		return err
	}
	if m.Fingerprint == "" || fingerprint != m.Fingerprint {
		return errors.New("Ludus files changed after the LXC state was staged; retry migration")
	}
	logStep("Copying the final database and WireGuard state into the LXC")
	archive := filepath.Join(m.Directory, "final-state.tar")
	if err = migrationWriteFinalState(archive, m.Info.DataDirectory, current.DataDirectory, "/etc/wireguard", "/var/lib/misc/dnsmasq.leases"); err != nil {
		return err
	}
	if err = m.push(ctx, archive, migrationGuestFinalState, 0600); err != nil {
		return err
	}
	if err = m.guest(ctx, "systemctl", "stop", "wg-quick@wg0"); err != nil {
		return err
	}
	if err = m.guest(ctx, migrationGuestBinary, "--migration-final-import", migrationGuestFinalState); err != nil {
		return err
	}
	if err = m.guest(ctx, "systemctl", "start", "wg-quick@wg0"); err != nil {
		return err
	}
	if err = m.forward(ctx, "wireguard"); err != nil {
		return err
	}
	if err = m.resetWireGuardSessions(ctx); err != nil {
		return err
	}
	if err = commandRun(ctx, "systemctl", "stop", "wg-quick@wg0", "dnsmasq"); err != nil {
		return err
	}
	m.CutoverStarted = true
	if err = m.save(); err != nil {
		return err
	}
	for _, node := range m.Network.Nodes {
		if err = m.nodeCutover(ctx, migrationNodeIO{node}, m.Network); err != nil {
			return err
		}
	}
	path := fmt.Sprintf("/nodes/%s/lxc/%d/config", m.Network.Owner, m.CandidateVMID)
	var config map[string]any
	if err = migrationAPI(ctx, path, &config); err != nil {
		return err
	}
	nic, ok := config["net1"].(string)
	if !ok {
		return errors.New("candidate is missing net1")
	}
	var fields []string
	for _, field := range strings.Split(nic, ",") {
		if !strings.HasPrefix(field, "link_down=") {
			fields = append(fields, field)
		}
	}
	if err = commandRun(ctx, "pvesh", "set", path, "--net1", strings.Join(fields, ",")); err != nil {
		return err
	}
	if err = m.guest(ctx, "ip", "link", "set", "eth1", "up"); err != nil {
		return err
	}
	return m.guest(ctx, migrationGuestBinary, "--migration-announce", "eth1", "192.0.2.254")
}
func (m *Migration) MoveNICs(ctx context.Context) error {
	if err := m.moveGuestNICs(ctx, true); err != nil {
		return err
	}
	return m.guest(ctx, migrationGuestBinary, "--migration-announce", "eth1", "192.0.2.254")
}
func (m *Migration) StartForwarding(ctx context.Context) error { return m.forward(ctx, "start") }
func (m *Migration) resetWireGuardSessions(ctx context.Context) error {
	if m.Network.NoWireGuardForward {
		return nil
	}
	seen := map[string]bool{}
	for _, address := range m.Network.HostAddresses {
		if seen[address] {
			continue
		}
		seen[address] = true
		cmd := exec.CommandContext(ctx, "conntrack", "-D", "-p", "udp", "--orig-dst", address, "--dport", strconv.Itoa(m.Network.WireGuardPort))
		cmd.Env = append(os.Environ(), "LC_ALL=C")
		out, err := cmd.CombinedOutput()
		if err != nil {
			var exit *exec.ExitError
			if errors.As(err, &exit) && exit.ExitCode() == 1 && strings.Contains(string(out), "0 flow entries have been deleted") {
				continue
			}
			return fmt.Errorf("cannot reset previous WireGuard connection: %w: %s", err, strings.TrimSpace(string(out)))
		}
	}
	return nil
}
func (m *Migration) Commit(ctx context.Context) error {
	if err := os.MkdirAll(filepath.Dir(migrationInstalledBinary), 0755); err != nil {
		return err
	}
	// This is also the host's native status executable, owned by the installer cutover.
	if err := copyFile(filepath.Join(m.Directory, "ludus-installer"), migrationInstalledBinary, 0755); err != nil {
		return err
	}
	unitFile, err := os.OpenFile(migrationForwardUnit, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
	if err != nil {
		return fmt.Errorf("cannot exclusively create migration forwarding service: %w", err)
	}
	m.UnitOwned = true
	if err = m.save(); err != nil {
		unitFile.Close()
		return err
	}
	unit := fmt.Sprintf("[Unit]\nDescription=Preserve the host-installed Ludus API and WireGuard endpoints\nWants=network-online.target\nAfter=network-online.target\nBefore=pve-guests.service\n[Service]\nType=oneshot\nRemainAfterExit=yes\nExecStart=%s --migration-forward-start %s\nExecStop=%s --migration-forward-stop %s\n[Install]\nWantedBy=multi-user.target\n", migrationInstalledBinary, m.Directory, migrationInstalledBinary, m.Directory)
	_, writeErr := io.WriteString(unitFile, unit)
	if err = errors.Join(writeErr, unitFile.Close()); err != nil {
		return err
	}
	if err := commandRun(ctx, "systemctl", "daemon-reload"); err != nil {
		return err
	}
	if err := commandRun(ctx, "systemctl", "enable", "--now", "ludus-lxc-forwarding.service"); err != nil {
		return err
	}
	if err := commandRun(ctx, "systemctl", "disable", "ludus", "ludus-admin", "wg-quick@wg0", "dnsmasq"); err != nil {
		return err
	}
	if err := commandRun(ctx, "pct", "set", strconv.Itoa(m.CandidateVMID), "--onboot", "1"); err != nil {
		return err
	}
	if err := m.removeHelpers(ctx); err != nil {
		return err
	}
	m.Committed = true
	if err := m.save(); err != nil {
		m.Committed = false
		return err
	}
	m.releaseLock()
	logStep("Migration committed. Original data and rollback state: %s", m.Directory)
	return nil
}
func migrationStopCandidate(ctx context.Context, id int, run func(context.Context, string, ...string) ([]byte, error)) error {
	if id == 0 {
		return nil
	}
	vmid := strconv.Itoa(id)
	status, err := run(ctx, "pct", "status", vmid)
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(status)) != "status: stopped" {
		if _, err = run(ctx, "pct", "stop", vmid); err != nil {
			return fmt.Errorf("cannot stop candidate %d; refusing to reactivate duplicate host services: %w", id, err)
		}
	}
	if _, err = run(ctx, "pct", "set", vmid, "--onboot", "0"); err != nil {
		return fmt.Errorf("cannot disable candidate %d autostart; rollback incomplete: %w", id, err)
	}
	status, err = run(ctx, "pct", "status", vmid)
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(status)) != "status: stopped" {
		return errors.New("candidate remains active; rollback incomplete")
	}
	return nil
}
func (m *Migration) Rollback(ctx context.Context) error {
	if m.Committed {
		m.releaseLock()
		return nil
	}
	rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Minute)
	defer cancel()
	ctx = rollbackCtx
	defer m.releaseLock()
	var failures []error
	attempt := func(err error) {
		if err != nil {
			failures = append(failures, err)
		}
	}
	attempt(m.stopAPIBridge(ctx, false))
	// Never revive the original endpoints while an owned candidate can still serve them.
	if m.CandidateVMID != 0 {
		var config map[string]any
		path := fmt.Sprintf("/nodes/%s/lxc/%d/config", m.Network.Owner, m.CandidateVMID)
		if err := migrationAPI(ctx, path, &config); err != nil {
			return errors.Join(append(failures, err)...)
		}
		description, ok := config["description"].(string)
		// PVE's config parser appends one newline to the stored comment.
		// Normalize only that terminator, not independently edited whitespace.
		if !ok || strings.TrimSuffix(description, "\n") != m.CandidateDescription() {
			return errors.Join(append(failures, errors.New("candidate ownership marker changed; refusing to stop an unowned guest"))...)
		}
	}
	if err := migrationStopCandidate(ctx, m.CandidateVMID, commandOutput); err != nil {
		return errors.Join(append(failures, err)...)
	}
	if m.UnitOwned {
		attempt(commandRun(ctx, "systemctl", "disable", "--now", "ludus-lxc-forwarding.service"))
		if err := os.Remove(migrationForwardUnit); err != nil && !errors.Is(err, os.ErrNotExist) {
			attempt(err)
		}
		attempt(commandRun(ctx, "systemctl", "daemon-reload"))
	}
	if m.Mutated {
		if len(m.ChangedNICs) > 0 {
			attempt(m.moveGuestNICs(ctx, false))
		}
		if m.SDNChanged {
			attempt(m.restoreSDN(ctx))
		}
		attempt(m.removeOwnedRules(ctx))
		for _, node := range m.Network.Nodes {
			if m.SDNChanged || m.CutoverStarted || len(m.NetworkWrites[node.Name]) > 0 {
				attempt(m.nodeRestore(ctx, migrationNodeIO{node}, m.Network))
			}
		}
		attempt(m.resetWireGuardSessions(ctx))
	}
	attempt(m.removeHelpers(ctx))
	return errors.Join(failures...)
}
func (m *Migration) releaseLock() {
	if m.lock != nil {
		m.lock.Close()
		m.lock = nil
	}
}
func (m *Migration) removeHelpers(ctx context.Context) error {
	var failures []error
	for _, node := range m.Network.Nodes {
		path := m.Helpers[node.Name]
		if !node.Local && path != "" {
			if err := (migrationNodeIO{node}).run(ctx, "rm", "-rf", "--", filepath.Dir(path)); err != nil {
				failures = append(failures, err)
			}
		}
	}
	return errors.Join(failures...)
}
