package githubrelease

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
)

func TestOfficialReleaseSignatureAndIdentity(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	old := OfficialPublicKeyHex
	OfficialPublicKeyHex = hex.EncodeToString(pub)
	defer func() { OfficialPublicKeyHex = old }()
	m := OfficialManifest{Schema: 1, Repo: SelfRepository, RepositoryID: 1, ReleaseID: 2, AssetID: 3, Tag: "v0.2.0", Sequence: 2, Platform: "darwin/arm64", MinimumOS: "14.0", Asset: "frmnt_0.2.0_darwin_arm64.tar.gz", Size: 1, SHA256: strings.Repeat("a", 64), LauncherProtocol: 1, StateSchemaMin: 1, StateSchemaMax: 1}
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	signature := ed25519.Sign(priv, raw)
	r, err := ResolveOfficialLocal(SelfRecipe("latest"), raw, signature)
	if err != nil || r.SelfSequence() != 2 {
		t.Fatalf("%+v %v", r, err)
	}
	changed := r
	changed.AssetID++
	if changed.Validate() == nil {
		t.Fatal("changed asset identity accepted")
	}
	changed = r
	changed.SHA256 = strings.Repeat("b", 64)
	if changed.Validate() == nil {
		t.Fatal("changed archive digest accepted")
	}
	changed = r
	changed.OfficialSignature = append([]byte(nil), signature...)
	changed.OfficialSignature[0] ^= 1
	if changed.Validate() == nil {
		t.Fatal("bad signature accepted")
	}
	OfficialPublicKeyHex = ""
	if r.Validate() == nil {
		t.Fatal("missing trust anchor accepted")
	}
}
