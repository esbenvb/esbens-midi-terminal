package hostmidi

// The byte layouts of the Windows USB hub requests that read a device's
// descriptors (usbioctl.h, which packs its structures to 1 byte). They are here,
// without a build constraint, so that they are tested on every platform; only
// usbdesc_windows.go sends them.

import (
	"encoding/binary"
	"unicode/utf16"
)

const (
	ioctlUSBGetNodeInformation              = 0x220408
	ioctlUSBGetNodeConnectionInformationEx  = 0x220448
	ioctlUSBGetDescriptorFromNodeConnection = 0x220410

	usbDescriptorRequestHeader = 12 // ConnectionIndex (4) + the setup packet (8)
	usbDeviceConnected         = 1  // USB_CONNECTION_STATUS DeviceConnected

	usbDescDevice = 1
	usbDescConfig = 2
	usbDescString = 3
)

// hubPorts reads bNumberOfPorts from a USB_NODE_INFORMATION reply: NodeType
// (4 bytes), then the hub descriptor, whose third byte it is.
func hubPorts(b []byte) int {
	if len(b) < 7 {
		return 0
	}
	return int(b[6])
}

// connectionInfoRequest is a USB_NODE_CONNECTION_INFORMATION_EX buffer for port.
// The reply carries the device descriptor at 4..22, DeviceIsHub at 24 and the
// connection status at 31..35, with room for the pipe list behind.
func connectionInfoRequest(port uint32) []byte {
	b := make([]byte, 512)
	binary.LittleEndian.PutUint32(b, port)
	return b
}

// connectedDevice reads what a connection-information reply says: whether a
// device (not a hub) is there, and its device descriptor.
func connectedDevice(b []byte) (desc []byte, ok bool) {
	if len(b) < 35 {
		return nil, false
	}
	if binary.LittleEndian.Uint32(b[31:35]) != usbDeviceConnected || b[24] != 0 {
		return nil, false
	}
	return b[4:22], true
}

// descriptorRequest is a USB_DESCRIPTOR_REQUEST for GET_DESCRIPTOR(typ, index)
// at port, with room for length bytes of reply.
func descriptorRequest(port uint32, typ, index uint8, lang uint16, length int) []byte {
	b := make([]byte, usbDescriptorRequestHeader+length)
	binary.LittleEndian.PutUint32(b, port)
	b[4] = 0x80 // device to host, standard, device
	b[5] = 0x06 // GET_DESCRIPTOR
	binary.LittleEndian.PutUint16(b[6:], uint16(typ)<<8|uint16(index))
	binary.LittleEndian.PutUint16(b[8:], lang)
	binary.LittleEndian.PutUint16(b[10:], uint16(length))
	return b
}

// stringDescriptor decodes a string descriptor (bLength, 3, UTF-16LE).
func stringDescriptor(d []byte) string {
	if len(d) < 2 || d[1] != usbDescString {
		return ""
	}
	n := int(d[0])
	if n > len(d) {
		n = len(d)
	}
	u := make([]uint16, 0, (n-2)/2)
	for i := 2; i+1 < n; i += 2 {
		u = append(u, binary.LittleEndian.Uint16(d[i:]))
	}
	return string(utf16.Decode(u))
}
