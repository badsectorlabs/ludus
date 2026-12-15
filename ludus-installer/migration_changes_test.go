package main

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

func hostChangesFixture() (*Migration, *Options) {
	m := &Migration{Network: migrationNetworkPlan{
		Owner: "pve",
		Nodes: []ClusterNode{{Name: "pve", IP: "10.0.0.1", Local: true}, {Name: "pve2", IP: "10.0.0.2"}},
		Snapshots: map[string]migrationNodeSnapshot{
			"pve": {
				Files:  map[string]migrationSavedFile{"interfaces": {Data: []byte("auto vmbr1000\niface vmbr1000 inet static\n\taddress 192.0.2.254/24\n\tpost-up ip route add 10.1.0.0/16 via 192.0.2.101\n\nsource /etc/network/interfaces.d/*\n")}},
				Routes: []migrationRoute{{Destination: "10.1.0.0/16", Device: "vmbr1000"}},
			},
			"pve2": {Files: map[string]migrationSavedFile{"interfaces": {Data: []byte("auto vmbr0\n")}}},
		},
		NATBridge: "vmbr1000", NATGateway: "192.0.2.49", Zone: "ludus", ZoneExists: true,
		VNets:  map[string]migrationVNet{"ludusnat": {Name: "ludusnat", Zone: "ludus"}, "r1": {Name: "r1", Zone: "ludus"}},
		Ranges: []migrationRange{{ID: "JD", Number: 1}},
		Bridge: "ludusmgmt", IP: "172.31.253.2/30", Gateway: "172.31.253.1", AutoManagement: true, Uplink: "vmbr0",
		Guests: []migrationGuest{{Node: "pve", VMID: 101, Old: map[string]string{"net0": "virtio=BC:24:11:00:00:01,bridge=vmbr1001"}, New: map[string]string{"net0": "virtio=BC:24:11:00:00:01,bridge=r1"}}},
		Port:   8080, AdminPort: 8081, WireGuardPort: 51820,
	}}
	opts := &Options{VMID: 150, IP: "172.31.253.2/30", Bridge: "ludusmgmt", NATIP: "192.0.2.254", Storage: "local-lvm", RootFSSize: 250}
	return m, opts
}

func TestMigrationHostChangesFollowThePlan(t *testing.T) {
	m, opts := hostChangesFixture()
	text := hostChangesText(m.hostChanges(opts))
	for _, want := range []string{
		"Create the bridge ludusmgmt with address 172.31.253.1/30",
		"Create the Proxmox API token root@pam!ludus-lxc-150",
		"Make the SDN VNet r1 VLAN-aware.",
		"Remove the legacy NAT address and range routes from /etc/network/interfaces on pve.",
		"Add \"source /etc/network/interfaces.d/*\" to /etc/network/interfaces on pve2.",
		"Route 10.1.0.0/16 and 198.51.100.0/24 through the LXC (192.0.2.254 on ludusnat) on pve,",
		"forward TCP 8080 (Ludus API) and UDP 51820 (WireGuard) on this host's addresses",
		"Delete this host's conntrack entries for UDP 51820",
		"Reconnect the network interfaces of VM 101 to the SDN VNets (vmbr1001 → r1).",
		"Copy this installer to /var/lib/ludus-migration on pve2",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("change list lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "on ludusnat) on pve2") || strings.Contains(text, "Turn off SNAT") {
		t.Errorf("change list names changes the plan does not make:\n%s", text)
	}

	opts.NoWireGuardForward, opts.TokenID = true, "root@pam!existing"
	text = hostChangesText(m.hostChanges(opts))
	for _, unwanted := range []string{"WireGuard)", "conntrack entries", "conntrack package with apt-get", "API token root@pam!"} {
		if strings.Contains(text, unwanted) {
			t.Errorf("change list without WireGuard forwarding and with a supplied token still mentions %q:\n%s", unwanted, text)
		}
	}
}

func TestMigrationReviewWrapsHostChangesAndConfirmsAsMigrate(t *testing.T) {
	m, _ := installerUIFixture(t, func(opts *Options, _ *Inventory) { opts.MigrateHost = true })
	m.migration, _ = hostChangesFixture()
	o := m.candidate()
	m.hostChanges = m.migration.hostChanges(&o)
	m.Update(tea.WindowSizeMsg{Width: 54, Height: 20})
	m.review = true
	lines := m.reviewLines(m.reviewWidth())
	for _, line := range lines {
		if lipgloss.Width(line) > m.reviewWidth() {
			t.Fatalf("review row exceeds %d columns: %q", m.reviewWidth(), line)
		}
	}
	if view := m.reviewView(); !strings.Contains(view, "Migrate") || !strings.Contains(view, "Before the switchover") {
		t.Fatalf("migration review must open with the host changes and confirm with Migrate:\n%s", view)
	}
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnd})
	if !strings.Contains(m.reviewView(), "CA certificate") {
		t.Fatal("End must reach the settings after the host changes")
	}
}
