package ludusapi

import (
	"fmt"
	"ludusapi/models"
	"os"
	"regexp"

	yaml "sigs.k8s.io/yaml"
)

func GetIPForVMFromConfig(targetRange *models.Range, vmName string) string {
	configBytes, err := os.ReadFile(ludusInstallPath + "/ranges/" + targetRange.RangeId() + "/range-config.yml")
	if err != nil {
		return "null"
	}

	// LudusConfig is a struct that represents the range config file
	// It is defined in yaml_validate.go
	var config LudusConfig
	err = yaml.Unmarshal(configBytes, &config)
	if err != nil {
		return "null"
	}

	rangeIDTemplateRegex := regexp.MustCompile(`{{\s*range_id\s*}}`)

	// Loop through VMs looking for a match
	for _, vm := range config.Ludus {
		vmNameToCompare := rangeIDTemplateRegex.ReplaceAllString(vm.VMName, targetRange.RangeId())
		if vmNameToCompare == vmName && vm.ForceIP {
			return fmt.Sprintf("10.%d.%d.%d", targetRange.RangeNumber(), vm.VLAN, vm.IPLastOctet)
		}
	}

	return "null"
}

var routerRangeID = regexp.MustCompile(`{{\s*range_id\s*}}`)

// A migrated installation can still use the original router template and
// naming scheme. Resolve the same default as the Ansible router play.
func defaultRouterVMName(rangeID string) string {
	data, err := os.ReadFile(ludusInstallPath + "/ansible/server-config.yml")
	var defaults struct {
		Name string `json:"default_router_vm_name"`
	}
	if err == nil && yaml.Unmarshal(data, &defaults) == nil && defaults.Name != "" {
		return routerRangeID.ReplaceAllString(defaults.Name, rangeID)
	}
	return fmt.Sprintf("%s-router-debian13-x64", rangeID)
}

// GetRouterVMName returns the router VM name for the given range
// TODO parse the vm descriptions to get the router and not depend on the config file or name
func GetRouterVMName(targetRange *models.Range) (string, error) {
	id := targetRange.RangeId()
	configBytes, err := os.ReadFile(ludusInstallPath + "/ranges/" + id + "/range-config.yml")
	var config struct {
		Router struct {
			Name string `json:"vm_name"`
		} `json:"router"`
	}
	if err == nil && yaml.Unmarshal(configBytes, &config) == nil && config.Router.Name != "" {
		return routerRangeID.ReplaceAllString(config.Router.Name, id), nil
	}
	return defaultRouterVMName(id), nil
}
