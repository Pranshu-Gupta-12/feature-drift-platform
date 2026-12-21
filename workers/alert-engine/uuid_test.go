package main

import "testing"

func TestUUIDv5_RFC4122Vector(t *testing.T) {
	// Python: uuid.uuid5(uuid.NAMESPACE_DNS, "python.org")
	dns := [16]byte{0x6b, 0xa7, 0xb8, 0x10, 0x9d, 0xad, 0x11, 0xd1, 0x80, 0xb4, 0x00, 0xc0, 0x4f, 0xd4, 0x30, 0xc8}
	if got := uuidV5(dns, "python.org"); got != "886313e1-3b8a-5372-9b90-0c9aee199e5d" {
		t.Fatalf("uuidV5 = %s", got)
	}
}

func TestAlertEventID_DeterministicAndDistinctPerInterval(t *testing.T) {
	a := "c0c0c0c0-c0c0-4c0c-8c0c-c0c0c0c0c0c0"
	w1, w2 := t0, t0.Add(windowLen)
	if alertEventID(a, kindNew, w1) != alertEventID("C0C0C0C0-C0C0-4C0C-8C0C-C0C0C0C0C0C0", kindNew, w1) {
		t.Fatal("event id depends on id case")
	}
	ids := map[string]bool{}
	for _, id := range []string{alertEventID(a, kindNew, w1), alertEventID(a, kindRenotify, w1), alertEventID(a, kindRenotify, w2),
		alertEventID("d0d0d0d0-c0c0-4c0c-8c0c-c0c0c0c0c0c0", kindRenotify, w2)} {
		if ids[id] || !isUUID(id) || id[14] != '5' {
			t.Fatalf("event id %s duplicated or malformed", id)
		}
		ids[id] = true
	}
}
