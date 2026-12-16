package hostmidi

import (
	"bytes"
	"encoding/binary"
	"testing"
)

func TestDescriptorRequestLayout(t *testing.T) {
	b := descriptorRequest(3, usbDescString, 7, 0x0409, 255)
	want := []byte{3, 0, 0, 0, 0x80, 0x06, 7, 3, 0x09, 0x04, 255, 0}
	if !bytes.Equal(b[:12], want) || len(b) != 12+255 {
		t.Errorf("header % x (len %d), want % x (len %d)", b[:12], len(b), want, 12+255)
	}
}

func TestConnectedDevice(t *testing.T) {
	b := connectionInfoRequest(2)
	copy(b[4:], []byte{18, 1, 0, 2, 0xEF, 2, 1, 64, 0x8A, 0x2E, 0x09, 0x00, 0, 1, 1, 2, 3, 1})
	binary.LittleEndian.PutUint32(b[31:], usbDeviceConnected)
	d, ok := connectedDevice(b)
	if !ok || d[15] != 2 || binary.LittleEndian.Uint16(d[8:]) != 0x2E8A {
		t.Errorf("device % x, %v", d, ok)
	}
	b[24] = 1 // a hub
	if _, ok := connectedDevice(b); ok {
		t.Error("a hub was taken for a device")
	}
	b[24] = 0
	binary.LittleEndian.PutUint32(b[31:], 0) // NoDeviceConnected
	if _, ok := connectedDevice(b); ok {
		t.Error("an empty port was taken for a device")
	}
}

func TestStringDescriptor(t *testing.T) {
	d := []byte{2 + 2*8, 3}
	for _, r := range "JT MINI🎹" {
		if r > 0xFFFF {
			d = append(d, 0x3C, 0xD8, 0xB9, 0xDF) // U+1F3B9 as a surrogate pair
			continue
		}
		d = binary.LittleEndian.AppendUint16(d, uint16(r))
	}
	d[0] = byte(len(d))
	if got := stringDescriptor(d); got != "JT MINI🎹" {
		t.Errorf("got %q", got)
	}
	if stringDescriptor([]byte{4, 2, 0, 0}) != "" || stringDescriptor(nil) != "" {
		t.Error("not a string descriptor, but decoded")
	}
	if hubPorts([]byte{1, 0, 0, 0, 9, 0x29, 7}) != 7 || hubPorts(nil) != 0 {
		t.Error("hubPorts")
	}
}
