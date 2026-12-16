//go:build windows && amd64

package hostmidi

// Reading the device's own descriptors on Windows: Windows' USB-MIDI driver
// (usbaudio.sys) names the ports "EMM MIDI server", "MIDIIN2 (EMM MIDI server)",
// ..., which says nothing about the instruments, so the jack names are read
// from the device itself. Every USB hub (root hubs included) is asked for the
// devices on its ports, the same requests USBView makes: no driver, no
// administrator rights, and the device is only sent standard GET_DESCRIPTOR
// requests.

import (
	"encoding/binary"
	"strings"

	"golang.org/x/sys/windows"
)

// guidUSBHub is GUID_DEVINTERFACE_USB_HUB.
var guidUSBHub = windows.GUID{Data1: 0xf18a0e88, Data2: 0xc30c, Data3: 0x11d0, Data4: [8]byte{0x88, 0x15, 0x00, 0xa0, 0xc9, 0x06, 0xbe, 0xd8}}

func ioctl(h windows.Handle, code uint32, buf []byte) ([]byte, error) {
	var n uint32
	if err := windows.DeviceIoControl(h, code, &buf[0], uint32(len(buf)), &buf[0], uint32(len(buf)), &n, nil); err != nil {
		return nil, err
	}
	return buf[:n], nil
}

// readDescriptor asks the device on port of hub for a descriptor.
func readDescriptor(hub windows.Handle, port uint32, typ, index uint8, lang uint16, length int) ([]byte, error) {
	b, err := ioctl(hub, ioctlUSBGetDescriptorFromNodeConnection, descriptorRequest(port, typ, index, lang, length))
	if err != nil {
		return nil, err
	}
	if len(b) < usbDescriptorRequestHeader {
		return nil, nil
	}
	return b[usbDescriptorRequestHeader:], nil
}

// usbMIDIFunctions finds the first connected USB device whose product string
// is product (letter case ignored) and returns its MIDI functions, cables named.
// found is false if there is no such device.
func usbMIDIFunctions(product string) (fns []MIDIFunction, found bool) {
	hubs, err := windows.CM_Get_Device_Interface_List("", &guidUSBHub, windows.CM_GET_DEVICE_INTERFACE_LIST_PRESENT)
	if err != nil {
		return nil, false
	}
	for _, path := range hubs {
		if fns, found = fromHub(path, product); found {
			return fns, true
		}
	}
	return nil, false
}

func fromHub(path, product string) ([]MIDIFunction, bool) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, false
	}
	hub, err := windows.CreateFile(p, windows.GENERIC_WRITE, windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		return nil, false
	}
	defer windows.CloseHandle(hub)
	info, err := ioctl(hub, ioctlUSBGetNodeInformation, make([]byte, 256))
	if err != nil {
		return nil, false
	}
	for port := uint32(1); port <= uint32(hubPorts(info)); port++ {
		ci, err := ioctl(hub, ioctlUSBGetNodeConnectionInformationEx, connectionInfoRequest(port))
		if err != nil {
			continue
		}
		dev, ok := connectedDevice(ci)
		if !ok || len(dev) < 18 || dev[15] == 0 { // no device, a hub, or no product string
			continue
		}
		lang := uint16(0x0409)
		if l, err := readDescriptor(hub, port, usbDescString, 0, 0, 255); err == nil && len(l) >= 4 && l[1] == usbDescString {
			lang = binary.LittleEndian.Uint16(l[2:])
		}
		str := func(i uint8) string {
			if i == 0 {
				return ""
			}
			d, err := readDescriptor(hub, port, usbDescString, i, lang, 255)
			if err != nil {
				return ""
			}
			return stringDescriptor(d)
		}
		if !strings.EqualFold(str(dev[15]), product) {
			continue
		}
		head, err := readDescriptor(hub, port, usbDescConfig, 0, 0, 9)
		if err != nil || len(head) < 4 {
			return nil, true
		}
		total := int(binary.LittleEndian.Uint16(head[2:]))
		cfg, err := readDescriptor(hub, port, usbDescConfig, 0, 0, total)
		if err != nil {
			return nil, true
		}
		cache := map[uint8]string{}
		return ParseMIDIConfig(cfg, func(i uint8) string {
			s, ok := cache[i]
			if !ok {
				s = str(i)
				cache[i] = s
			}
			return s
		}), true
	}
	return nil, false
}
