# shellcheck shell=bash
# Controller dependency pins shared by the appliance build and Enterprise
# release media. See python-requirements.txt and ../ansible/requirements.yml
# for Python and Ansible pins.
# Checksums are the upstream release SHA256SUMS entries for linux amd64.
: "${PACKER_VERSION:=1.11.2}"
: "${PACKER_LINUX_AMD64_SHA256:=ced13efc257d0255932d14b8ae8f38863265133739a007c430cae106afcfc45a}"
: "${PACKER_PROXMOX_VERSION:=1.2.4}"
: "${PACKER_PROXMOX_LINUX_AMD64_SHA256:=5c110d8603c47bcbec7d9c831586d81db2110d9a2ed0fb36202068507666c0e6}"
: "${PACKER_ANSIBLE_VERSION:=1.1.1}"
: "${PACKER_ANSIBLE_LINUX_AMD64_SHA256:=488cef44d7e5e26bbca22362381dca874fd772122a6993b9d45c3d90f91f56d4}"
: "${BLOCKY_VERSION:=0.30.0}"
: "${BLOCKY_LINUX_X86_64_SHA256:=1641ec6821abd39ff61cf47f343f518c33a1973c64ad6c0deb030b0f02d9ef30}"
: "${LUDUS_SOURCE_BSL_URL:=https://github.com/badsectorlabs/ludus-source-bsl.git}"
