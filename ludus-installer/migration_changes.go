package main

import (
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// migrationRollbackNote follows the change list: it states what a failed
// migration leaves behind.
const migrationRollbackNote = "If a step fails before the migration commits, the installer reverts the network, SDN, firewall, VM and service changes. The LXC is stopped but kept, as are the API token, the conntrack package and /var/lib/ludus-migration."

// hostChangeGroup lists the changes one phase of the migration makes.
type hostChangeGroup struct {
	Title string
	Items []string
}

// hostChanges lists, in order, every change the migration makes to the
// Proxmox host and cluster with the confirmed options, so the administrator
// can confirm them before anything changes. It reads only the plan.
func (m *Migration) hostChanges(o *Options) []hostChangeGroup {
	c := m.Network
	ip := strings.Split(o.IP, "/")[0]
	// on names the nodes a change applies to; a single host needs none.
	on := func(nodes ...string) string {
		if len(c.Nodes) < 2 {
			return ""
		}
		return " on " + listText(nodes)
	}
	var before, switchover, commit []string
	add := func(list *[]string, format string, args ...any) {
		*list = append(*list, fmt.Sprintf(format, args...))
	}
	var peers, peerIncludes []string
	ownerInclude := false
	for _, node := range c.Nodes {
		included := migrationIncludePattern.Match(c.Snapshots[node.Name].Files["interfaces"].Data)
		if node.Local {
			ownerInclude = !included
			continue
		}
		peers = append(peers, node.Name)
		if !included {
			peerIncludes = append(peerIncludes, node.Name)
		}
	}

	if !o.NoWireGuardForward && !m.hasConntrack && !o.Offline {
		add(&before, "Install the conntrack package with apt-get.")
	}
	add(&before, "Create /var/lib/ludus-migration/upgrade.* for the rollback journal, a copy of this installer, and the exported Ludus state (state.tar, without ISO files). It is kept after the migration.")
	if len(peers) > 0 {
		add(&before, "Copy this installer to /var/lib/ludus-migration on %s for their network changes; the copies are removed when the migration commits.", listText(peers))
	}
	if c.AutoManagement {
		add(&before, "Create the bridge %s with address %s/30 for the LXC's management interface, saved in /etc/network/interfaces.d/ludus-migration.", c.Bridge, c.Gateway)
	}
	if ownerInclude {
		add(&before, "Add \"source /etc/network/interfaces.d/*\" to /etc/network/interfaces%s.", on(c.Owner))
	}
	if o.TokenID == "" {
		add(&before, "Create the Proxmox API token root@pam!ludus-lxc-%d without privilege separation, for Ludus in the LXC.", o.VMID)
	}
	if !c.ZoneExists {
		add(&before, "Create the SDN zone %s (simple, PVE IPAM).", c.Zone)
	}
	var vnets, aware []string
	for _, name := range migrationTargetBridges(c.Ranges) {
		if v, ok := c.VNets[name]; !ok {
			vnets = append(vnets, name)
		} else if name != "ludusnat" && v.VLANAware == 0 {
			aware = append(aware, name)
		}
	}
	if len(vnets) > 0 {
		add(&before, "Create the SDN %s %s in zone %s.", plural(len(vnets), "VNet"), listText(vnets), c.Zone)
	}
	if len(aware) > 0 {
		add(&before, "Make the SDN %s %s VLAN-aware.", plural(len(aware), "VNet"), listText(aware))
	}
	for _, subnet := range c.Subnets {
		if subnet.Gateway != "" {
			add(&before, "Turn off SNAT on the ludusnat subnet %s and remove its gateway %s.", subnet.Name, subnet.Gateway)
		} else {
			add(&before, "Turn off SNAT on the ludusnat subnet %s.", subnet.Name)
		}
	}
	add(&before, "Apply the SDN configuration (pvesh set /cluster/sdn).")
	add(&before, "Add %s/24 to ludusnat%s as the range NAT gateway, saved in %s.", c.NATGateway, on(c.Owner), filepath.Join(migrationNetworkRoot, migrationGatewayFragment))
	add(&before, "Insert iptables rules for the LXC at %s: masquerade its traffic out %s, forward its traffic, accept its Proxmox API connections on TCP 8006, and drop packets from 127.0.0.0/8 arriving on %s. Every rule carries the comment ludus-migration:upgrade.*.", ip, c.Uplink, c.Bridge)
	if c.Snapshots[c.Owner].IPForward != "1" {
		add(&before, "Turn on IPv4 forwarding (net.ipv4.ip_forward=1).")
	}
	add(&before, "Create LXC %d with a %d GiB root filesystem on %s, eth0 on %s at %s, and eth1 on ludusnat at %s/24, which stays down until the switchover.", o.VMID, o.RootFSSize, o.Storage, o.Bridge, o.IP, o.NATIP)
	var plugins []string
	if m.downloadEnterprise || o.EnterprisePlugin != "" {
		plugins = append(plugins, "Enterprise")
	}
	if m.downloadAntisandbox {
		plugins = append(plugins, "Anti-Sandbox")
	}
	if len(plugins) > 0 {
		add(&before, "Install the %s plugin %s into the LXC as licensed plugins.", listText(plugins), plural(len(plugins), "package"))
	}

	add(&switchover, "Stop %s on this host. A temporary bridge holds new Ludus API connections until the LXC is ready.", listText(migrationHostServices))
	add(&switchover, "Move 192.0.2.254 from %s on this host to the LXC.", c.NATBridge)
	for _, node := range c.Nodes {
		files := c.Snapshots[node.Name].Files
		var changed []string
		for _, name := range sortedKeys(files) {
			text := string(files[name].Data)
			if name == "interfaces" || strings.HasPrefix(name, "interfaces.d/") && name != "interfaces.d/sdn" && name != migrationGatewayFragment {
				if migrationRemoveLegacyHooks(text, c.NATBridge, c.Ranges) != text {
					changed = append(changed, filepath.Join(migrationNetworkRoot, name))
				}
			} else if slices.Contains(migrationRouteHooks, name) && migrationRemoveRouteBlocks(text, c.Ranges) != text {
				changed = append(changed, filepath.Join(migrationNetworkRoot, name))
			}
		}
		if len(changed) > 0 {
			add(&switchover, "Remove the legacy NAT address and range routes from %s%s.", listText(changed), on(node.Name))
		}
	}
	if len(peerIncludes) > 0 {
		add(&switchover, "Add \"source /etc/network/interfaces.d/*\" to /etc/network/interfaces on %s.", listText(peerIncludes))
	}
	for _, node := range c.Nodes {
		var routes []string
		for _, r := range c.Ranges {
			destination := fmt.Sprintf("10.%d.0.0/16", r.Number)
			if slices.ContainsFunc(c.Snapshots[node.Name].Routes, func(route migrationRoute) bool {
				return route.Destination == destination && (route.Device == c.NATBridge || route.Device == "ludusnat")
			}) {
				routes = append(routes, destination)
			}
		}
		if node.Local {
			routes = append(routes, "198.51.100.0/24")
		}
		if len(routes) > 0 {
			add(&switchover, "Route %s through the LXC (192.0.2.254 on ludusnat)%s, saved in %s.", listText(routes), on(node.Name), filepath.Join(migrationNetworkRoot, migrationGatewayFragment))
		}
	}
	ports := []string{fmt.Sprintf("TCP %d (Ludus API)", c.Port)}
	if c.ExposeAdminPort {
		ports = append(ports, fmt.Sprintf("TCP %d (admin API)", c.AdminPort))
	}
	if !o.NoWireGuardForward {
		ports = append(ports, fmt.Sprintf("UDP %d (WireGuard)", c.WireGuardPort))
	}
	add(&switchover, "Insert iptables rules that forward %s on this host's addresses to the LXC, and masquerade the range NAT network 192.0.2.0/24 out %s.", listText(ports), c.Uplink)
	if c.RouteLocalnet != "1" {
		add(&switchover, "Turn on net.ipv4.conf.%s.route_localnet, so connections to localhost on those ports reach the LXC.", c.Bridge)
	}
	if !o.NoWireGuardForward {
		add(&switchover, "Delete this host's conntrack entries for UDP %d, so WireGuard clients reconnect to the LXC.", c.WireGuardPort)
	}
	var vms, moves []string
	for _, guest := range c.Guests {
		changed := false
		for _, key := range sortedKeys(guest.Old) {
			if migrationNICEqual(guest.Old[key], guest.New[key]) {
				continue
			}
			changed = true
			from, to := migrationNICBridge(guest.Old[key]), migrationNICBridge(guest.New[key])
			if move := from + " → " + to; from != to && !slices.Contains(moves, move) {
				moves = append(moves, move)
			}
		}
		if changed {
			vms = append(vms, strconv.Itoa(guest.VMID))
		}
	}
	if len(moves) > 0 {
		slices.Sort(moves)
		add(&switchover, "Reconnect the network interfaces of %s %s to the SDN VNets (%s).", plural(len(vms), "VM"), listText(vms), strings.Join(moves, ", "))
	} else if len(vms) > 0 {
		add(&switchover, "Update the network interfaces of %s %s for the SDN VNets.", plural(len(vms), "VM"), listText(vms))
	}

	add(&commit, "Install %s and enable ludus-lxc-forwarding.service, which restores the forwarding rules and settings at boot.", migrationInstalledBinary)
	add(&commit, "Disable %s at boot. Their files, including /opt/ludus and /etc/wireguard, stay on this host.", listText(migrationHostServices))
	add(&commit, "Start LXC %d at boot.", o.VMID)
	add(&commit, "Write /etc/ludus-lxc.json and point /usr/local/bin/ludus-install-status at the installer's status command.")
	if m.releasesLicense && !o.Offline {
		add(&commit, "Release this host's license activation, so the LXC can activate the license.")
	}
	return []hostChangeGroup{
		{"Before the switchover (Ludus keeps running)", before},
		{"During the switchover (the API and WireGuard pause briefly)", switchover},
		{"Once the LXC is healthy (the migration commits)", commit},
	}
}

// hostChangesText renders the change list as plain text.
func hostChangesText(groups []hostChangeGroup) string {
	var b strings.Builder
	b.WriteString("The migration makes these changes to this Proxmox host:\n")
	for _, group := range groups {
		fmt.Fprintf(&b, "\n%s:\n", group.Title)
		for _, item := range group.Items {
			fmt.Fprintf(&b, "  - %s\n", item)
		}
	}
	fmt.Fprintf(&b, "\n%s\n\n", migrationRollbackNote)
	return b.String()
}

// listText joins items as an English list: "a", "a and b", "a, b and c".
func listText(items []string) string {
	if len(items) < 2 {
		return strings.Join(items, "")
	}
	return strings.Join(items[:len(items)-1], ", ") + " and " + items[len(items)-1]
}

func plural(count int, noun string) string {
	if count == 1 {
		return noun
	}
	return noun + "s"
}

func sortedKeys[V any](values map[string]V) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}
