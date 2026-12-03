package tunnel

import (
	"bytes"
	"strings"
	"testing"
)

func TestUUIDIdentity(t *testing.T) {
	uuid, err := GenerateUUID()
	if err != nil {
		t.Fatal(err)
	}
	key, err := KeyFromUUID(uuid)
	if err != nil || len(key) != 32 {
		t.Fatalf("generated UUID rejected: %v", err)
	}
	uppercase, err := KeyFromUUID(strings.ToUpper(uuid))
	if err != nil || !bytes.Equal(key, uppercase) || Namespace(key) != Namespace(uppercase) {
		t.Fatal("UUID case changed identity")
	}
	otherUUID, err := GenerateUUID()
	if err != nil {
		t.Fatal(err)
	}
	otherKey, err := KeyFromUUID(otherUUID)
	if err != nil || bytes.Equal(key, otherKey) || Namespace(key) == Namespace(otherKey) {
		t.Fatal("different UUIDs shared an identity")
	}
	for _, invalid := range []string{
		"", "secret", strings.Repeat("a", 64),
		"550e8400e29b41d4a716446655440000",
		"{550e8400-e29b-41d4-a716-446655440000}",
		"550e8400-e29b-11d4-a716-446655440000", // UUID v1
		"550e8400-e29b-41d4-7716-446655440000", // wrong variant
		"550e8400-e29b-41d4-a716-44665544000z",
	} {
		if _, err := KeyFromUUID(invalid); err == nil {
			t.Errorf("accepted invalid UUID %q", invalid)
		}
	}
}
