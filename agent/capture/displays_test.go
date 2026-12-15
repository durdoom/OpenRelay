package capture

import "testing"

func TestDisplaysEnumerate(t *testing.T) {
	ds := Displays()
	if len(ds) == 0 {
		t.Skip("no enumerable displays on this machine")
	}
	primary := 0
	for i, d := range ds {
		if d.W <= 0 || d.H <= 0 {
			t.Fatalf("display %d: bad bounds %+v", i, d)
		}
		if d.Primary {
			primary++
		}
	}
	if primary != 1 {
		t.Fatalf("exactly one primary expected, got %d in %+v", primary, ds)
	}
	if _, ok := displayByIndex(ds[0].Index); !ok {
		t.Fatalf("displayByIndex(%d) not found", ds[0].Index)
	}
	if _, ok := displayByIndex(len(ds) + 40); ok {
		t.Fatal("out-of-range display index must not resolve")
	}
	vb := VirtualBounds()
	if !vb.Empty() && vb.Dx() < ds[0].W {
		t.Fatalf("virtual desktop %v smaller than display %d", vb, ds[0].W)
	}
}
