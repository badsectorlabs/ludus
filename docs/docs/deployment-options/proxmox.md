---
title: Proxmox
---

# Proxmox

By default Ludus will install as an LXC and use the Proxmox instance. You can nest a Ludus instance inside an existing Proxmox host/cluster for testing/development.

1. Create a Proxmox VM in Proxmox. Use CPU type `host` to expose nested virtualization. You'll want to allocate lots of RAM (no balloon) and disk!
2. Install Ludus in the Proxmox VM as you would normally.