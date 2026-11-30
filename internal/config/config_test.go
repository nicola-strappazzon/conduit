package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestValidate(t *testing.T) {
	valid := Defaults()
	valid.Target = "i-bastion"
	valid.LocalPort = "3306"
	valid.RemotePort = "5432"
	valid.Host = "database.internal"

	tests := []struct {
		name string
		cfg  Config
		want string
	}{
		{name: "valid", cfg: valid},
		{name: "host key change with AWS", cfg: Config{Provider: "aws", AcceptHostKeyChange: true}, want: "--accept-host-key-change is only supported with Azure"},
		{name: "invalid listen address", cfg: Config{Target: "i-bastion", LocalPort: "3306", RemotePort: "3306", Host: "db.internal", ListenAddress: "invalid"}, want: "--listen-address must be an IP address"},
		{name: "missing values", cfg: Defaults(), want: `required flag(s) "target", "local-port", "remote-port", "host" not set`},
		{name: "non-numeric port", cfg: Config{Target: "i-bastion", LocalPort: "invalid", RemotePort: "3306", Host: "database.internal"}, want: "--local-port must be an integer between 1 and 65535"},
		{name: "port outside range", cfg: Config{Target: "i-bastion", LocalPort: "65536", RemotePort: "3306", Host: "database.internal"}, want: "--local-port must be an integer between 1 and 65535"},
		{name: "invalid host", cfg: Config{Target: "i-bastion", LocalPort: "3306", RemotePort: "3306", Host: "database;internal"}, want: "--host must be a hostname or IP address"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := test.cfg.Validate()
			if test.want == "" {
				assert.NoError(t, err)
			} else {
				assert.EqualError(t, err, test.want)
			}
		})
	}
}

func TestAzureValidation(t *testing.T) {
	c := Defaults()
	c.Provider = "azure"
	c.AzureSubscription = "sub"
	c.AzureResourceGroup = "group"
	c.AzureBastion = "bastion"
	c.Host = "database.internal"
	c.LocalPort = "3307"
	c.RemotePort = "3306"
	for _, target := range []string{
		"/subscriptions/sub/resourceGroups/group/providers/Microsoft.Compute/virtualMachines/vm",
		"/subscriptions/sub/resourceGroups/group/providers/Microsoft.Compute/virtualMachineScaleSets/console/virtualMachines/1",
	} {
		c.Target = target
		assert.NoError(t, c.Validate())
	}
	c.NoSSORefresh = true
	assert.ErrorContains(t, c.Validate(), "only supported with AWS")
	c.NoSSORefresh = false
	c.Target = "i-aws-instance"
	assert.ErrorContains(t, c.Validate(), "Azure VM")
	c.Target = "/subscriptions/sub/resourceGroups/group/providers/Microsoft.Compute/virtualMachines/vm"
	c.AzureBastion = ""
	assert.ErrorContains(t, c.Validate(), `"bastion"`)
	c.Provider = "unknown"
	assert.ErrorContains(t, c.Validate(), "--provider")
}
