// cliagent_update_capability.go — `capabilities.cliUpdate`: which CLIs this
// computer can move to an exact version, and how each is installed.

package main

// cliUpdateCapabilityVersion is the version of the `__cli_update__` contract.
const cliUpdateCapabilityVersion = 1

// cliUpdateCapability is shared-constants CLI_UPDATE_CAPABILITY. A CLI is
// listed only when its install was recognised; terminal-service sends
// `__cli_update__` for no other.
type cliUpdateCapability struct {
	Version int                                 `json:"version"`
	Agents  map[string]cliUpdateAgentCapability `json:"agents"`
}

type cliUpdateAgentCapability struct {
	Method string `json:"method"`
}

// currentCLIUpdateCapability looks at every CLI in the table. A var, so the
// suite never reads the developer's own installs (TestMain).
var currentCLIUpdateCapability = detectCLIUpdateCapability

func detectCLIUpdateCapability() *cliUpdateCapability {
	capability := &cliUpdateCapability{
		Version: cliUpdateCapabilityVersion,
		Agents:  map[string]cliUpdateAgentCapability{},
	}
	host := cliUpdateHost()
	for cliID := range cliUpdateSpecs {
		provider, ok := cliSmokeProviders[cliID]
		if !ok {
			continue
		}
		if install, ok := detectCLIInstall(host, cliID, provider.resolvePath()); ok {
			capability.Agents[cliID] = cliUpdateAgentCapability{Method: install.method}
		}
	}
	return capability
}

func sameCLIUpdateCapability(a, b *cliUpdateCapability) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.Version != b.Version || len(a.Agents) != len(b.Agents) {
		return false
	}
	for cliID, agent := range a.Agents {
		if other, ok := b.Agents[cliID]; !ok || other != agent {
			return false
		}
	}
	return true
}
