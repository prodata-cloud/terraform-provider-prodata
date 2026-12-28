package client

import "context"

// GetPrimaryInterfaceID returns the id of the main network interface of vm: the one in the VM's own
// network (LocalNetworkID). The panel's primary flag does not say which that is, as an interface
// with a gateway has it too. Of several interfaces in that network it is the one with the VM's
// private address, and then the one with the lowest id. A nil id without an error means that the
// panel lists no interface in that network.
func (c *Client) GetPrimaryInterfaceID(ctx context.Context, vm *Vm, opts *RequestOpts) (*int64, error) {
	nics, err := c.GetVmLocalNetworks(ctx, vm.ID, opts)
	if err != nil {
		return nil, err
	}

	var found *int64
	var foundHasAddress bool
	for _, nic := range nics {
		if nic.NetworkID == nil || *nic.NetworkID != vm.LocalNetworkID {
			continue
		}
		hasAddress := nic.IP != nil && *nic.IP == vm.PrivateIP
		switch {
		case found == nil,
			hasAddress && !foundHasAddress,
			hasAddress == foundHasAddress && nic.ID < *found:
			found, foundHasAddress = &nic.ID, hasAddress
		}
	}
	return found, nil
}
