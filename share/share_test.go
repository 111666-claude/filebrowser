package share

import (
	"encoding/json"
	"testing"
)

// A share persisted before MaxDownloads/Downloads existed is stored as JSON
// without those keys. Decoding such a record must leave it unlimited rather
// than accidentally zero slots.
func TestLegacyRecordDecodesAsUnlimited(t *testing.T) {
	t.Parallel()

	const legacy = `{"hash":"h","path":"/projects","userID":1,"expire":0,"password_hash":"x","token":"y"}`

	var link Link
	if err := json.Unmarshal([]byte(legacy), &link); err != nil {
		t.Fatalf("legacy record failed to decode: %v", err)
	}

	if link.MaxDownloads != 0 || link.Downloads != 0 {
		t.Fatalf("legacy record decoded with non-zero quota fields: %+v", link)
	}
	if link.RemainingDownloads(0) != -1 {
		t.Fatalf("legacy record is not unlimited: remaining=%d", link.RemainingDownloads(0))
	}
	if link.IsDownloadExhausted(0) {
		t.Fatal("legacy record must not be treated as exhausted")
	}
}
