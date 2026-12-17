// emmterm's CoreMIDI driver.
//
// WHY. macOS throws away what a *virtual* source sends beyond about 100 KB per
// ten seconds (internal/vport/cm_pace.go); sources that belong to a driver have no
// such limit. So this driver owns the devices that applications see, and only
// passes bytes between them and emmterm. It runs inside the Mac's MIDI server: a
// crash here takes all MIDI down for a moment. Keep it small.
//
//   application <- source "JT MINI"      <- driver <- hidden "feed" <- emmterm
//   application -> destination "JT MINI" -> driver -> hidden "back" -> emmterm
//
// The hidden ports belong to one device, "emmterm". All of them are made when the
// server starts, before any program is connected: the server tells every program
// about a port that is added, hidden or not, and some (Chrome) then connect to it.
// That would keep a device online for ever, and show an instrument twice.
//
// emmterm asks for a pair with an OPEN message (proto.h) and connects to its "back" port. A device is online
// for exactly as long as something is connected to "back", so it goes away by
// itself when emmterm ends, however it ends.
//
// Threads: everything that changes the setup runs on the server's main run loop.
// send_() runs on its I/O thread and only reads a slot's endpoints. The hidden ones
// never change; src changes only when the slot of an offline device is given to
// another name.
#include "proto.h"
#include <CoreFoundation/CFPlugInCOM.h>
#include <CoreMIDI/CoreMIDI.h>
#include <CoreMIDI/MIDIDriver.h>
#include <os/log.h>

#define LOG(...) os_log(OS_LOG_DEFAULT, "emmterm driver: " __VA_ARGS__)
#define SLOTS 64 // ports at the same time, of all emmterms

typedef struct {
	char name[NAME_MAX_BYTES + 1];
	MIDIDeviceRef dev;
	MIDIEndpointRef src, dst;   // what applications see
	MIDIEndpointRef feed, back; // hidden: from and to emmterm
	bool online;
	uint32_t opened; // when, as a count of openings (0: never used)
} slot;

static slot g_slot[SLOTS];
static uint32_t g_opened;
static MIDIDeviceRef g_hidden;
static MIDIEndpointRef g_ctl_src;
static CFRunLoopRef g_main;
static MIDIDriverInterface *g_self;
static char g_kind_ctl, g_kind_feed, g_kind_dst; // (their addresses are the refCons)

static void set_int(MIDIObjectRef o, CFStringRef p, SInt32 v) { MIDIObjectSetIntegerProperty(o, p, v); }
static int32_t uid(MIDIObjectRef o) { SInt32 v = 0; MIDIObjectGetIntegerProperty(o, kMIDIPropertyUniqueID, &v); return v; }

static void on_main(void (^f)(void)) {
	CFRunLoopPerformBlock(g_main, kCFRunLoopCommonModes, f);
	CFRunLoopWakeUp(g_main);
}

static OSStatus hidden_pair(CFStringRef name, MIDIEndpointRef *src, MIDIEndpointRef *dst) {
	MIDIEntityRef e = 0;
	OSStatus st = MIDIDeviceAddEntity(g_hidden, name, true, 1, 1, &e);
	if (st) return st;
	*src = MIDIEntityGetSource(e, 0);
	*dst = MIDIEntityGetDestination(e, 0);
	if (!*src || !*dst) return kMIDIUnknownEndpoint;
	set_int(*src, kMIDIPropertyPrivate, 1);
	set_int(*dst, kMIDIPropertyPrivate, 1);
	return noErr;
}

// make_device gives s the device that r asks for, in place of an earlier one. It
// starts offline.
static OSStatus make_device(slot *s, const request *r) {
	CFStringRef name = CFStringCreateWithCString(NULL, r->name, kCFStringEncodingUTF8);
	if (!name) return kMIDIInvalidClient;
	MIDIEntityRef e = 0;
	if (s->dev) MIDISetupRemoveDevice(s->dev);
	s->dev = s->src = s->dst = 0;
	s->name[0] = 0;
	OSStatus st = MIDIDeviceCreate(&g_self, name, CFSTR("emmterm"), name, &s->dev);
	if (!st) {
		set_int(s->dev, kMIDIPropertyOffline, 1);
		st = MIDIDeviceAddEntity(s->dev, name, false, 1, 1, &e);
		if (!st) st = MIDISetupAddDevice(s->dev);
		if (st) { MIDIDeviceDispose(s->dev); s->dev = 0; }
	}
	CFRelease(name);
	if (st) return st;
	s->src = MIDIEntityGetSource(e, 0);
	s->dst = MIDIEntityGetDestination(e, 0);
	// The same IDs as emmterm's virtual ports have, so what applications remember
	// fits both. If one is taken, the ID that the system gave stays.
	if (r->src_uid) set_int(s->src, kMIDIPropertyUniqueID, r->src_uid);
	if (r->dst_uid) set_int(s->dst, kMIDIPropertyUniqueID, r->dst_uid);
	strcpy(s->name, r->name);
	MIDIEndpointSetRefCons(s->dst, s, &g_kind_dst);
	return noErr;
}

static void answer(const request *r, int status, const slot *s) {
	uint8_t m[REPLY_LEN];
	build_reply(m, r, status, s ? uid(s->feed) : 0, s ? uid(s->back) : 0, s ? uid(s->src) : 0, s ? uid(s->dst) : 0);
	MIDIPacketList pl;
	MIDIPacketListAdd(&pl, sizeof pl, MIDIPacketListInit(&pl), 0, sizeof m, m);
	MIDIReceived(g_ctl_src, &pl);
}

static void handle(const request *r) {
	if (r->version != PROTO_VERSION) { answer(r, ST_VERSION, NULL); return; }
	if (r->op != OP_OPEN) { answer(r, ST_OK, NULL); return; }
	slot *s = NULL;
	for (int i = 0; i < SLOTS && !s; i++) if (g_slot[i].dev && !strcmp(g_slot[i].name, r->name)) s = &g_slot[i];
	if (s && s->online) { answer(r, ST_BUSY, NULL); return; }
	if (!s) { // a free slot, else the one that has been out of use longest
		for (int i = 0; i < SLOTS; i++) if (!g_slot[i].online && (!s || g_slot[i].opened < s->opened)) s = &g_slot[i];
		if (!s) { answer(r, ST_FULL, NULL); return; }
		OSStatus st = make_device(s, r);
		if (st) { LOG("no device: %d", (int)st); answer(r, ST_FAILED, NULL); return; }
	}
	s->opened = ++g_opened;
	answer(r, ST_OK, s);
}

// ---- called by the MIDI server ----

static OSStatus start(MIDIDriverRef self, MIDIDeviceListRef known) {
	g_main = CFRunLoopGetCurrent();
	// What an earlier run of the server left in its settings is of no use: devices
	// are made when emmterm asks for them.
	for (ItemCount i = MIDIDeviceListGetNumberOfDevices(known); i-- > 0;) MIDISetupRemoveDevice(MIDIDeviceListGetDevice(known, i));
	MIDIEndpointRef dst = 0;
	OSStatus st = MIDIDeviceCreate(self, CFSTR("emmterm"), CFSTR("emmterm"), CFSTR("emmterm"), &g_hidden);
	if (st) return st;
	// (Its ports are private, the device is not: a private one could not be removed
	// from the settings once the driver is uninstalled.)
	st = hidden_pair(CFSTR("emmterm control"), &g_ctl_src, &dst);
	for (int i = 0; i < SLOTS && !st; i++) st = hidden_pair(CFSTR("emmterm link"), &g_slot[i].back, &g_slot[i].feed);
	if (!st) st = MIDISetupAddDevice(g_hidden);
	for (int i = 0; i < SLOTS && !st; i++) st = MIDIEndpointSetRefCons(g_slot[i].feed, &g_slot[i], &g_kind_feed);
	if (!st) st = MIDIObjectSetIntegerProperty(g_ctl_src, kMIDIPropertyUniqueID, CTL_SRC_UID);
	if (!st) st = MIDIObjectSetIntegerProperty(dst, kMIDIPropertyUniqueID, CTL_DST_UID);
	if (!st) st = MIDIEndpointSetRefCons(dst, NULL, &g_kind_ctl);
	LOG("started, status %d", (int)st);
	return st;
}

static OSStatus send_(MIDIDriverRef self, const MIDIPacketList *pl, void *ref, void *kind) {
	const slot *s = ref;
	if (kind == &g_kind_feed) return s->src ? MIDIReceived(s->src, pl) : noErr;
	if (kind == &g_kind_dst) return MIDIReceived(s->back, pl);
	if (kind != &g_kind_ctl) return noErr;
	static collector c;
	const MIDIPacket *p = &pl->packet[0];
	for (UInt32 i = 0; i < pl->numPackets; i++, p = MIDIPacketNext(p))
		for (int k = 0; k < p->length; k++) {
			request r;
			if (collect(&c, p->data[k]) && parse_request(c.m, c.n, &r)) on_main(^{ handle(&r); });
		}
	return noErr;
}

static OSStatus enable_source(MIDIDriverRef self, MIDIEndpointRef src, Boolean on) {
	on_main(^{
		for (int i = 0; i < SLOTS; i++) {
			slot *s = &g_slot[i];
			if (s->back != src || !s->dev || s->online == !!on) continue;
			s->online = on;
			set_int(s->dev, kMIDIPropertyOffline, !on);
		}
	});
	return noErr;
}

static OSStatus find(MIDIDriverRef self, MIDIDeviceListRef l) { return noErr; }
static OSStatus stop(MIDIDriverRef self) { return noErr; }
static OSStatus configure(MIDIDriverRef self, MIDIDeviceRef d) { return noErr; }
static OSStatus flush_(MIDIDriverRef self, MIDIEndpointRef d, void *a, void *b) { return noErr; }
static OSStatus monitor(MIDIDriverRef self, MIDIEndpointRef d, const MIDIPacketList *p) { return noErr; }

static HRESULT query(void *self, REFIID iid, LPVOID *out) {
	CFUUIDRef u = CFUUIDCreateFromUUIDBytes(NULL, iid);
	bool ok = CFEqual(u, kMIDIDriverInterface2ID) || CFEqual(u, IUnknownUUID);
	CFRelease(u);
	*out = ok ? &g_self : NULL;
	return ok ? S_OK : E_NOINTERFACE;
}
static ULONG add_ref(void *self) { return 1; } // (one static object, never freed)
static ULONG release(void *self) { return 1; }

static MIDIDriverInterface g_table = {NULL, query, add_ref, release, find, start, stop, configure, send_, enable_source, flush_, monitor};
static MIDIDriverInterface *g_self = &g_table;

__attribute__((visibility("default"))) void *EMMTermDriverFactory(CFAllocatorRef a, CFUUIDRef type) {
	return CFEqual(type, kMIDIDriverTypeID) ? &g_self : NULL;
}
