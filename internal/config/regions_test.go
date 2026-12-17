package config

import (
	"reflect"
	"testing"
)

func TestBridgeRegions(t *testing.T) {
	for _, bad := range []string{"west=host", "a@-1=host:443", "east@100=host:443", "a=host:0", "a=h:1,B=H:1", "A=a:1,a=b:2", "a=h:1,b=h:2,c=h:3,d=h:4,e=h:5,f=h:6,g=h:7"} {
		if _, err := ParseRegions(bad); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
	entries, err := ParseRegions("backup@5=[::1]:443,east=e.example:443,west=w.example:443")
	if err != nil {
		t.Fatal(err)
	}
	if got := FormatRegions(entries); got != "east=e.example:443,west=w.example:443,backup@5=[::1]:443" {
		t.Fatal(got)
	}
	plan, err := (Config{BridgeAddr: "e.example:443", BridgeRegions: entries}).Regions()
	if err != nil || !reflect.DeepEqual(entries, plan) {
		t.Fatal("primary repeated")
	}
	old, err := (Config{BridgeAddr: "legacy:443"}).Regions()
	if err != nil || len(old) != 1 || old[0].Addr != "legacy:443" {
		t.Fatal("legacy address lost")
	}
}
