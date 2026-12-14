package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestOfflineUpdatePreservesSiteRouterAndAddsReleaseVariables(t *testing.T) {
	for _, tt := range []struct{ name, setting, want string }{
		{"legacy playbook", "", "debian-11-x64-server-template"},
		{"explicit site template", "default_router_template_name: site-template\n", "site-template"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root, stage := t.TempDir(), t.TempDir()
			old := "defaults:\n  timezone: Europe/London\ndefault_router_vm_name: '{{ range_id }}-site'\n" + tt.setting
			migrationTestWrite(t, root, "ansible/server-config.yml", old)
			migrationTestWrite(t, root, "ansible/range-management/ludus.yml", `- vars:
    template_vm_name: "{{ router.template | default('debian-11-x64-server-template') }}"
`)
			migrationTestWrite(t, root, "bundled.yml", "default_router_template_name: new-template\nludus_machine_credentials_dir: /new/path\n")
			if err := stageUpdateDefaults(root, stage, filepath.Join(root, "bundled.yml")); err != nil {
				t.Fatal(err)
			}
			values, err := migrationReadYAML(filepath.Join(stage, "opt/ludus/ansible/server-config.yml"))
			if err != nil || values["default_router_template_name"] != tt.want || values["default_router_vm_name"] != "{{ range_id }}-site" || values["ludus_machine_credentials_dir"] != "/new/path" || values["defaults"].(map[interface{}]interface{})["timezone"] != "Europe/London" {
				t.Fatalf("staged defaults: %v (%v)", values, err)
			}
			if b, err := os.ReadFile(filepath.Join(root, "ansible/server-config.yml")); err != nil || string(b) != old {
				t.Fatal("preflight modified the live defaults")
			}
		})
	}
}
