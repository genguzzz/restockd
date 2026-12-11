package ppflight

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"testing"
)

func TestSolveAltchaRealChallenge(t *testing.T) {
	raw, err := os.ReadFile("../../../testdata/ppflight/altcha_challenge.json")
	if err != nil {
		t.Fatal(err)
	}
	payload, err := solveAltcha(context.Background(), raw)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Challenge struct {
			Parameters map[string]any `json:"parameters"`
			Signature  string         `json:"signature"`
		} `json:"challenge"`
		Solution altchaSolution `json:"solution"`
	}
	if err := json.Unmarshal(decoded, &got); err != nil {
		t.Fatal(err)
	}
	t.Logf("counter=%d took=%vms", got.Solution.Counter, got.Solution.Time)
	if got.Challenge.Signature == "" || got.Challenge.Parameters["keyPrefix"] != "9f66271a27dfa859ef57c6f9ea6a90ec" {
		t.Fatalf("challenge not echoed: %+v", got.Challenge)
	}
	if got.Solution.DerivedKey[:32] != "9f66271a27dfa859ef57c6f9ea6a90ec" {
		t.Fatalf("derived key %s", got.Solution.DerivedKey)
	}
}
