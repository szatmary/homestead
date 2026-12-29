package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/records"
)

// The setting commands, which call SettingsService: setting list and setting
// set.

// listSettings is `homestead setting list`.
func (c *invocation) listSettings(args []string) error {
	if _, err := c.parse("setting list", args, NoOperand, noFlags); err != nil {
		return err
	}
	r, err := c.connect()
	if err != nil {
		return err
	}
	defer r.close()
	resp, err := r.settings.Get(context.Background(), &pb.SettingsServiceGetRequest{})
	if err != nil {
		return r.fail(err)
	}
	c.printSettings(resp.GetSettings())
	return nil
}

// setSettings is `homestead setting set`: it sets the settings its flags
// name.
func (c *invocation) setSettings(args []string) error {
	ports := make([]uint, len(records.PortSettings))
	if _, err := c.parse("setting set", args, NoOperand, func(flags *flag.FlagSet) {
		for i, p := range records.PortSettings {
			flags.UintVar(&ports[i], p.Name, 0, portHelp[p.Name])
		}
	}); err != nil {
		return err
	}
	change := &pb.ClusterSettings{}
	named := false
	for i, p := range records.PortSettings {
		if ports[i] == 0 {
			continue
		}
		if ports[i] > 65535 {
			return usageError{fmt.Errorf("--%s takes a port, 1024 to 65535", p.Name)}
		}
		port := uint32(ports[i])
		*p.Field(change), named = &port, true
	}
	if !named {
		return usageError{errors.New("setting set needs --git-port, --services-port or --registry-port, 1024 to 65535")}
	}
	r, err := c.connect()
	if err != nil {
		return err
	}
	defer r.close()
	resp, err := r.settings.Set(context.Background(), &pb.SettingsServiceSetRequest{Settings: change})
	if err != nil {
		return r.fail(err)
	}
	c.printSettings(resp.GetSettings())
	return nil
}

// portHelp is what each port setting's flag says.
var portHelp = map[string]string{
	records.SettingGitPort:      "the port of git over SSH",
	records.SettingServicesPort: "the port of the services, on each node's loopback address",
	records.SettingRegistryPort: "the port of image pulls, on each node's loopback address",
}

// printSettings prints every port setting. A node of an older version leaves
// out of s those it does not know, and each is said to be missing.
func (c *invocation) printSettings(s *pb.ClusterSettings) {
	for _, p := range records.PortSettings {
		value := "not given by the cluster"
		if port := *p.Field(s); port != nil {
			value = fmt.Sprint(*port)
		}
		fmt.Fprintf(c.out, "%-13s  %s\n", p.Name, value)
	}
}
