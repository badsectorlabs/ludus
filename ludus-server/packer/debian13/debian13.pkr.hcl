variable "description" {
  type    = string
  default = "Debian 13 (Trixie) minimal x64 server."
}

variable "icon_path" {
  type    = string
  default = "icon.png"
}

data "http" "debian_checksums" {
  url = "https://cdimage.debian.org/debian-cd/current/amd64/iso-cd/SHA512SUMS"
}

locals {
  # Capture the checksum and filename for the AMD64 netinst ISO (excludes the debian-edu and debian-mac variants).
  debian_iso = regex(
    "(?m)^([0-9a-fA-F]{128})[ \\t]+\\*?(debian-[0-9.]+-amd64-netinst\\.iso)\\r?$",
    data.http.debian_checksums.body
  )
}

# The operating system. Can be wxp, w2k, w2k3, w2k8, wvista, win7, win8, win10, l24 (Linux 2.4), l26 (Linux 2.6+), solaris or other. Defaults to other.
variable "os" {
  type    = string
  default = "l26"
}

variable "vm_cpu_cores" {
  type    = string
  default = "2"
}

variable "vm_disk_size" {
  type    = string
  default = "60G"
}

variable "vm_memory" {
  type    = string
  default = "4096"
}

variable "vm_name" {
  type    = string
  default = "debian-13-x64-server-template"
}

variable "ssh_password" {
  type    = string
  default = "debian"
}

variable "ssh_username" {
  type    = string
  default = "debian"
}

# This block has to be in each file or packer won't be able to use the variables
variable "proxmox_url" {
  type = string
}
variable "proxmox_host" {
  type = string
}
variable "proxmox_storage_pool" {
  type = string
}
variable "proxmox_storage_format" {
  type = string
}
variable "proxmox_skip_tls_verify" {
  type = bool
}
variable "proxmox_pool" {
  type = string
}
variable "iso_storage_pool" {
  type = string
}
# Passed by the Ludus API but unused here since the main 688d0c8 merge; see the MERGE NOTE in boot_iso.
variable "airgapped_install" {
  type    = bool
  default = false
}
variable "ansible_home" {
  type = string
}
variable "ludus_nat_interface" {
  type = string
}
variable "packer_http_bind_address" {
  type = string
}
####

locals {
  template_description = "Debian 13 template built ${legacy_isotime("2006-01-02 03:04:05")} username:password => debian:debian"
  # Unused since the main 688d0c8 merge; kept for restoring air-gapped builds (see the MERGE NOTE in boot_iso).
  airgapped_iso_file = "${var.iso_storage_pool}:iso/debian-13.7.0-amd64-netinst.iso"
}

source "proxmox-iso" "debian13" {
  boot_command = [
    "<down><tab><wait>", # non-graphical install
    "preseed/url=http://${var.packer_http_bind_address}:{{ .HTTPPort }}/debian-13-preseed.cfg ",
    "<wait>ludus_ca_url=http://${var.packer_http_bind_address}:{{ .HTTPPort }}/ludus-injected-ca.crt ",
    "<wait>language=en locale=en_US.UTF-8 ",
    "<wait>country=US keymap=us ",
    "<wait>hostname=debian13 domain=local ",
    "<enter><wait>",
  ]
  boot_key_interval = "100ms"
  boot_wait = "15s"
  http_directory = "./http"
  http_bind_address = "${var.packer_http_bind_address}"

  boot_iso {
    type              = "ide"
    # MERGE NOTE (main 688d0c8 into 2.4.0): main's runtime Debian 13 ISO lookup replaced the 2.4.0
    # air-gapped ISO selection. data.http.debian_checksums always fetches cdimage.debian.org and
    # Packer cannot make a data source conditional, so air-gapped Debian 13 builds fail until this
    # is reworked. Removed 2.4.0 lines (var.iso_checksum/var.iso_url were also removed by main):
    #   iso_checksum      = var.iso_checksum
    #   iso_file          = var.airgapped_install ? local.airgapped_iso_file : null
    #   iso_url           = var.airgapped_install ? null : var.iso_url
    #   iso_download_pve  = var.airgapped_install ? null : true
    iso_checksum      = "sha512:${local.debian_iso[0]}"
    iso_url           = "https://cdimage.debian.org/debian-cd/current/amd64/iso-cd/${local.debian_iso[1]}"
    iso_storage_pool  = "${var.iso_storage_pool}"
    iso_download_pve  = true
    unmount           = true
    keep_cdrom_device = false
  }

  communicator    = "ssh"
  cores           = "${var.vm_cpu_cores}"
  cpu_type        = "host"
  scsi_controller = "virtio-scsi-single"
  disks {
    disk_size    = "${var.vm_disk_size}"
    format       = "${var.proxmox_storage_format}"
    storage_pool = "${var.proxmox_storage_pool}"
    type         = "virtio"
    discard      = true
    io_thread    = true
  }
  pool                     = "${var.proxmox_pool}"
  insecure_skip_tls_verify = "${var.proxmox_skip_tls_verify}"
  memory                   = "${var.vm_memory}"
  network_adapters {
    bridge = "${var.ludus_nat_interface}"
    model  = "virtio"
  }
  node                 = "${var.proxmox_host}"
  os                   = "${var.os}"
  proxmox_url          = "${var.proxmox_url}"
  template_description = "${local.template_description}"
  vm_name              = "${var.vm_name}"
  ssh_password         = "${var.ssh_password}"
  ssh_username         = "${var.ssh_username}"
  ssh_wait_timeout     = "30m"
  task_timeout         = "20m" // On slow disks the imgcopy operation takes > 1m
}

build {
  sources = ["source.proxmox-iso.debian13"]

  provisioner "ansible" {
    playbook_file = "../ansible/inject-ca-certificate.yml"
    use_proxy     = false
    user          = "${var.ssh_username}"
    extra_arguments = ["--extra-vars", "{ansible_python_interpreter: /usr/bin/python3, ansible_password: ${var.ssh_password}, ansible_sudo_pass: ${var.ssh_password}}"]
    ansible_env_vars = ["ANSIBLE_HOME=${var.ansible_home}", "ANSIBLE_LOCAL_TEMP=${var.ansible_home}/tmp", "ANSIBLE_PERSISTENT_CONTROL_PATH_DIR=${var.ansible_home}/pc", "ANSIBLE_SSH_CONTROL_PATH_DIR=${var.ansible_home}/cp"]
    skip_version_check = true
  }

  provisioner "ansible" {
    playbook_file      = "../ansible/reset-ssh-host-keys.yml"
    use_proxy          = false
    user               = "${var.ssh_username}"
    extra_arguments    = ["--extra-vars", "{ansible_python_interpreter: /usr/bin/python3, ansible_password: ${var.ssh_password}, ansible_sudo_pass: ${var.ssh_password}}"]
    ansible_env_vars   = ["ANSIBLE_HOME=${var.ansible_home}", "ANSIBLE_LOCAL_TEMP=${var.ansible_home}/tmp", "ANSIBLE_PERSISTENT_CONTROL_PATH_DIR=${var.ansible_home}/pc", "ANSIBLE_SSH_CONTROL_PATH_DIR=${var.ansible_home}/cp"]
    skip_version_check = true
  }
}
