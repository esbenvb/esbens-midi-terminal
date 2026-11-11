package mdns

import (
	"net"
	"net/netip"
)

// SystemInterfaces lists the machine's network interfaces with their addresses.
// Enumeration can block for a while on Windows, which is why the Browser calls
// it off the run loop.
func SystemInterfaces() ([]Iface, error) {
	ifs, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	out := make([]Iface, 0, len(ifs))
	for _, i := range ifs {
		ifc := Iface{Index: i.Index, Name: i.Name, Flags: i.Flags}
		// An interface whose addresses cannot be read is listed without any, which
		// makes it unusable rather than failing the whole enumeration.
		if addrs, err := i.Addrs(); err == nil {
			for _, a := range addrs {
				ipn, ok := a.(*net.IPNet)
				if !ok {
					continue
				}
				ip, ok := netip.AddrFromSlice(ipn.IP)
				if !ok {
					continue
				}
				ones, bits := ipn.Mask.Size()
				ip = ip.Unmap()
				if ip.Is4() && bits == 128 {
					ones -= 96
				}
				if p := netip.PrefixFrom(ip, ones); p.IsValid() {
					ifc.Addrs = append(ifc.Addrs, p)
				}
			}
		}
		out = append(out, ifc)
	}
	return out, nil
}
