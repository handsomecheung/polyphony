package main

import (
	"encoding/json"
	"testing"
)

func TestRepositoryIDsAreJSONStrings(t *testing.T) {
	var repo repository
	if err := json.Unmarshal([]byte(`{"repository_id":"123","installation_id":"456"}`), &repo); err != nil {
		t.Fatal(err)
	}
	if repo.ID != 123 || repo.InstallationID != 456 {
		t.Fatalf("unexpected repository IDs: %+v", repo)
	}

	for _, input := range []string{
		`{"repository_id":123,"installation_id":"456"}`,
		`{"repository_id":"123","installation_id":456}`,
	} {
		if err := json.Unmarshal([]byte(input), &repo); err == nil {
			t.Fatalf("accepted an unquoted ID: %s", input)
		}
	}
}
