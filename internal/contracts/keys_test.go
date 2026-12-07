package contracts

import "testing"

func TestHashTag(t *testing.T) {
	tests := []struct {
		key  string
		want string
	}{
		{"lock:account:42", "lock:account:42"},
		{"lock:{account:42}", "account:42"},
		{"{user1000}.following", "user1000"},
		{"foo{}{bar}", "foo{}{bar}"},
		{"foo{{bar}}zap", "{bar"},
		{"foo{bar}{zap}", "bar"},
		{"{}", "{}"},
		{"{", "{"},
		{"}{", "}{"},
		{"a}b{c}", "c"},
		{"", ""},
	}
	for _, tt := range tests {
		t.Run(tt.key, func(t *testing.T) {
			if got := HashTag(tt.key); got != tt.want {
				t.Fatalf("HashTag(%q) = %q, want %q", tt.key, got, tt.want)
			}
		})
	}
}

func TestLockKeyServiceKeys(t *testing.T) {
	tests := []struct {
		key        LockKey
		wantEpoch  string
		wantHolder string
	}{
		{"lock:account:42", "fence:{lock:account:42}:epoch", "fence:{lock:account:42}:holder"},
		{"lock:{account:42}:balance", "fence:{account:42}:epoch", "fence:{account:42}:holder"},
	}
	for _, tt := range tests {
		t.Run(string(tt.key), func(t *testing.T) {
			if got := tt.key.EpochKey(); got != tt.wantEpoch {
				t.Fatalf("EpochKey = %q, want %q", got, tt.wantEpoch)
			}
			if got := tt.key.HolderKey(); got != tt.wantHolder {
				t.Fatalf("HolderKey = %q, want %q", got, tt.wantHolder)
			}
		})
	}
}

// clusterHashedPart is a direct port of keyHashSlot from Redis cluster.c:
// it returns the part of the key that Redis Cluster feeds into CRC16.
func clusterHashedPart(key []byte) []byte {
	var s int
	for s = 0; s < len(key); s++ {
		if key[s] == '{' {
			break
		}
	}
	if s == len(key) {
		return key
	}
	var e int
	for e = s + 1; e < len(key); e++ {
		if key[e] == '}' {
			break
		}
	}
	if e == len(key) || e == s+1 {
		return key
	}
	return key[s+1 : e]
}

func FuzzHashTag(f *testing.F) {
	for _, s := range []string{"lock:account:42", "{a}", "a{b}c", "{}", "{{}}", "x{}{y}", "}{", ""} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, key string) {
		want := string(clusterHashedPart([]byte(key)))
		if got := HashTag(key); got != want {
			t.Fatalf("HashTag(%q) = %q, Redis Cluster hashes %q", key, got, want)
		}
		// When the key has a tag, the service keys must hash to the same slot.
		if want != key {
			k := LockKey(key)
			if got := string(clusterHashedPart([]byte(k.EpochKey()))); got != want {
				t.Fatalf("EpochKey(%q) hashes %q, want %q", key, got, want)
			}
		}
	})
}
