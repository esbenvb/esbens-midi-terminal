package vport

// The messages between emmterm and its CoreMIDI driver. The format is described
// in ../cmdriver/plugin/proto.h, which the driver uses; both have to agree
// (driver_proto_test.go runs the one against the other).

const (
	drvVersion = 1
	drvCtlSrc  = 0x454D4D01 // unique ID of the hidden port that replies come from
	drvCtlDst  = 0x454D4D02 // and of the one that requests go to
	drvNameMax = 512        // bytes

	drvHello = 1
	drvOpen  = 2
	drvReply = 0x40

	drvOK      = 0
	drvOther   = 1 // the driver has another version
	drvBusy    = 2 // another emmterm has a port of that name
	drvFull    = 3
	drvFailed  = 4
	drvReplyLn = 32
)

func put7(b []byte, n int, v uint32) []byte {
	for i := n - 1; i >= 0; i-- {
		b = append(b, byte(v>>(7*i))&0x7F)
	}
	return b
}

func get7(b []byte) (v uint32) {
	for _, c := range b {
		v = v<<7 | uint32(c)
	}
	return v
}

// drvRequest builds a HELLO (no name) or an OPEN.
func drvRequest(op byte, req uint32, srcUID, dstUID int32, name string) []byte {
	b := put7([]byte{0xF0, 0x7D, 'E', 'M', drvVersion, op}, 4, req)
	if op == drvOpen {
		b = put7(put7(b, 5, uint32(srcUID)), 5, uint32(dstUID))
		for i := 0; i < len(name); i++ {
			b = append(b, name[i]>>4, name[i]&15)
		}
	}
	return append(b, 0xF7)
}

type drvAnswer struct {
	version, op, status byte
	req                 uint32
	feed, back          int32 // unique IDs of the hidden ports
	src, dst            int32 // and of those applications see
}

func parseDrvAnswer(m []byte) (a drvAnswer, ok bool) {
	if len(m) != drvReplyLn || string(m[:4]) != "\xF0\x7DEM" || m[5]&drvReply == 0 || m[drvReplyLn-1] != 0xF7 {
		return a, false
	}
	id := func(at int) int32 { return int32(get7(m[at : at+5])) }
	return drvAnswer{
		version: m[4], op: m[5] &^ drvReply, req: get7(m[6:10]), status: m[10],
		feed: id(11), back: id(16), src: id(21), dst: id(26),
	}, true
}
