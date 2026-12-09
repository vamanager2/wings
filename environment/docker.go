package environment

import (
	"context"
	"strconv"
	"sync"

	"emperror.dev/errors"
	"github.com/apex/log"
	cerrdefs "github.com/containerd/errdefs"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/client"

	"github.com/pterodactyl/wings/config"
)

var (
	_conce  sync.Once
	_client *client.Client
)

// Docker returns a docker client to be used throughout the codebase. Once a
// client has been created it will be returned for all subsequent calls to this
// function.
func Docker() (*client.Client, error) {
	var err error
	_conce.Do(func() {
		_client, err = client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	})
	return _client, errors.Wrap(err, "environment/docker: could not create client")
}

// ConfigureDocker configures the required network for the docker environment.
func ConfigureDocker(ctx context.Context) error {
	// Ensure the required docker network exists on the system.
	cli, err := Docker()
	if err != nil {
		return err
	}

	nw := config.Get().Docker.Network
	resource, err := cli.NetworkInspect(ctx, nw.Name, network.InspectOptions{})
	if err != nil {
		if !cerrdefs.IsNotFound(err) {
			return err
		}

		log.Info("creating missing vamanager2_0 interface, this could take a few seconds...")
		if err := createDockerNetwork(ctx, cli); err != nil {
			return err
		}
	}

	config.Update(func(c *config.Configuration) {
		c.Docker.Network.Driver = resource.Driver
		switch c.Docker.Network.Driver {
		case "host":
			c.Docker.Network.Interface = "127.0.0.1"
			c.Docker.Network.ISPN = false
		case "overlay":
			fallthrough
		case "weavemesh":
			c.Docker.Network.Interface = ""
			c.Docker.Network.ISPN = true
		default:
			c.Docker.Network.ISPN = false
		}
	})
	return nil
}

// Creates a new network on the machine if one does not exist already.
func createDockerNetwork(ctx context.Context, cli *client.Client) error {
	if err := chooseFreeSubnet(ctx, cli); err != nil {
		return err
	}
	nw := config.Get().Docker.Network
	enableIPv6 := true
	_, err := cli.NetworkCreate(ctx, nw.Name, network.CreateOptions{
		Driver:     nw.Driver,
		EnableIPv6: &enableIPv6,
		Internal:   nw.IsInternal,
		IPAM: &network.IPAM{
			Config: []network.IPAMConfig{{
				Subnet:  nw.Interfaces.V4.Subnet,
				Gateway: nw.Interfaces.V4.Gateway,
			}, {
				Subnet:  nw.Interfaces.V6.Subnet,
				Gateway: nw.Interfaces.V6.Gateway,
			}},
		},
		Options: map[string]string{
			"encryption": "false",
			"com.docker.network.bridge.default_bridge":       "false",
			"com.docker.network.bridge.enable_icc":           strconv.FormatBool(nw.EnableICC),
			"com.docker.network.bridge.enable_ip_masquerade": "true",
			"com.docker.network.bridge.host_binding_ipv4":    "0.0.0.0",
			"com.docker.network.bridge.name":                 "vamanager2_0",
			"com.docker.network.driver.mtu":                  strconv.FormatInt(nw.NetworkMTU, 10),
		},
	})
	if err != nil {
		return err
	}
	if nw.Driver != "host" && nw.Driver != "overlay" && nw.Driver != "weavemesh" {
		config.Update(func(c *config.Configuration) {
			c.Docker.Network.Interface = c.Docker.Network.Interfaces.V4.Gateway
		})
	}
	return nil
}

// chooseFreeSubnet moves the node network off the default subnet when something on the
// machine already uses it. A subnet the operator configured is never changed.
func chooseFreeSubnet(ctx context.Context, cli *client.Client) error {
	v4 := config.Get().Docker.Network.Interfaces.V4
	if v4.Subnet != DefaultV4Subnet {
		return nil
	}
	used, err := usedSubnets(ctx, cli)
	if err != nil || !subnetInUse(v4.Subnet, used) {
		return nil
	}
	subnet, gateway, ok := PickFreeSubnet(used)
	if !ok {
		return errors.New("environment/docker: no free subnet for the node network; set docker.network.interfaces.v4 in the configuration")
	}
	log.WithFields(log.Fields{"taken": v4.Subnet, "subnet": subnet}).Info("default docker subnet is in use on this machine, using a free one")
	config.Update(func(c *config.Configuration) {
		c.Docker.Network.Interfaces.V4.Subnet = subnet
		c.Docker.Network.Interfaces.V4.Gateway = gateway
	})
	if err := config.WriteToDisk(config.Get()); err != nil {
		log.WithField("error", err).Warn("could not save the chosen docker subnet to the configuration file")
	}
	return nil
}
