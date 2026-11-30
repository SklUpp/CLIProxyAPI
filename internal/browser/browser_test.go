package browser

import (
	"reflect"
	"testing"
)

func TestBrowserCandidatesAndroid(t *testing.T) {
	got := browserCandidates("android")
	want := []string{"termux-open-url", "am", "xdg-open"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("browserCandidates(android) = %v, want %v", got, want)
	}
}

func TestBrowserCommandAndroid(t *testing.T) {
	const url = "https://example.com"

	amCmd := browserCommand("am", url)
	wantAm := []string{"am", "start", "-a", "android.intent.action.VIEW", "-d", url}
	if !reflect.DeepEqual(amCmd.Args, wantAm) {
		t.Fatalf("browserCommand(am) Args = %v, want %v", amCmd.Args, wantAm)
	}

	termuxCmd := browserCommand("termux-open-url", url)
	wantTermux := []string{"termux-open-url", url}
	if !reflect.DeepEqual(termuxCmd.Args, wantTermux) {
		t.Fatalf("browserCommand(termux-open-url) Args = %v, want %v", termuxCmd.Args, wantTermux)
	}
}
