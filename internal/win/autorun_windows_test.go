//go:build windows

package win

import "testing"

func TestAutoRunRoundTrip(t *testing.T) {
	const name = "KuzelkyStreamTest"
	t.Cleanup(func() { _ = SetAutoRun(name, "") })
	if err := SetAutoRun(name, `"C:\x\KuzelkyStream.exe" -bez-prohlizece`); err != nil {
		t.Fatal(err)
	}
	if v, ok := AutoRun(name); !ok || v != `"C:\x\KuzelkyStream.exe" -bez-prohlizece` {
		t.Fatalf("AutoRun = %q, %v", v, ok)
	}
	if err := SetAutoRun(name, ""); err != nil {
		t.Fatal(err)
	}
	if _, ok := AutoRun(name); ok {
		t.Fatal("entry still there after removal")
	}
	if err := SetAutoRun(name, ""); err != nil { // removing a missing entry is fine
		t.Fatal(err)
	}
}
