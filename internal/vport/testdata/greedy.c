// A CoreMIDI client that does what Chrome does: it connects to every source it is
// told was added, without asking whether that source is hidden. Prints what it sees.
#include <CoreMIDI/CoreMIDI.h>
#include <stdio.h>
static MIDIPortRef g_in;
static void rd(const MIDIPacketList *pl, void *a, void *b) {}
static void note(const MIDINotification *n, void *ref) {
	if (n->messageID != kMIDIMsgObjectAdded) return;
	const MIDIObjectAddRemoveNotification *a = (const void *)n;
	if (a->childType != kMIDIObjectType_Source && a->childType != kMIDIObjectType_Destination) return;
	char name[300] = "";
	CFStringRef s = NULL;
	SInt32 hidden = 0;
	if (!MIDIObjectGetStringProperty(a->child, kMIDIPropertyName, &s) && s) CFStringGetCString(s, name, sizeof name, kCFStringEncodingUTF8);
	MIDIObjectGetIntegerProperty(a->child, kMIDIPropertyPrivate, &hidden);
	printf("added %s %u private=%d \"%s\"\n", a->childType == kMIDIObjectType_Source ? "source" : "destination", (unsigned)a->child, (int)hidden, name);
	if (a->childType == kMIDIObjectType_Source) MIDIPortConnectSource(g_in, a->child, NULL);
}
int main(void) {
	MIDIClientRef c;
	setvbuf(stdout, NULL, _IOLBF, 0);
	if (MIDIClientCreate(CFSTR("greedy"), note, NULL, &c) || MIDIInputPortCreate(c, CFSTR("in"), rd, NULL, &g_in)) return 1;
	printf("ready\n");
	CFRunLoopRun();
	return 0;
}
