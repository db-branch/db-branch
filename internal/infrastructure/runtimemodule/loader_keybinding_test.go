package runtimemodule_test

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/db-branch/db-branch/internal/infrastructure/runtimemodule"
)

// writeSource records how the module was installed (.source.json).
func (tr *tree) writeSource(keyID string) {
	tr.t.Helper()
	write(tr.t, filepath.Join(filepath.Dir(tr.man), runtimemodule.SourceMetadataFile),
		[]byte(`{"repo":"acme/db-branch-rt-clickhouse","tag":"v0.1.0","key_id":"`+keyID+`"}`), 0o644)
}

// trustSecondKey adds a second trusted key (another vendor's, or one an
// administrator trusted for another engine) and returns its private half.
func (tr *tree) trustSecondKey(keyID string) ed25519.PrivateKey {
	tr.t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		tr.t.Fatal(err)
	}
	write(tr.t, filepath.Join(tr.keys, keyID+".pub"), []byte(base64.StdEncoding.EncodeToString(pub)+"\n"), 0o644)
	return priv
}

func TestLoad_インストール時の鍵と同じ鍵の署名なら鍵が結び付いたものとして読む(t *testing.T) {
	tr := newTree(t)
	tr.writeSource("vendor-2026")

	got, err := tr.loader().Load("clickhouse")
	if err != nil {
		t.Fatal(err)
	}
	if !got.KeyBound {
		t.Errorf("KeyBound = false, want true (.source.json names the signing key)")
	}
}

func TestLoad_別の信頼鍵で署名し直したマニフェストは拒否する(t *testing.T) {
	// 攻撃: 別のエンジンのために信頼された鍵 other-2026 が、このエンジンの
	// マニフェストにも署名できてはならない(L3)。
	tr := newTree(t)
	tr.writeSource("vendor-2026")
	other := tr.trustSecondKey("other-2026")
	tr.sign("other-2026", other)

	_, err := tr.loader().Load("clickhouse")
	if !errors.Is(err, runtimemodule.ErrKeyNotBound) {
		t.Fatalf("signed by another trusted key = %v, want ErrKeyNotBound", err)
	}
	for _, want := range []string{"other-2026", "vendor-2026", "clickhouse"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %q", err, want)
		}
	}
}

func TestLoad_AllowUnsignedでも_署名を外して鍵の結び付けを回避できない(t *testing.T) {
	// 攻撃: 署名付きで入れたモジュールの manifest.json.sig を消して差し替える。
	tr := newTree(t)
	tr.writeSource("vendor-2026")
	if err := os.Remove(tr.man + ".sig"); err != nil {
		t.Fatal(err)
	}
	l := tr.loader()
	l.AllowUnsigned = true
	if _, err := l.Load("clickhouse"); !errors.Is(err, runtimemodule.ErrKeyNotBound) {
		t.Fatalf("unsigned but installed with a key = %v, want ErrKeyNotBound", err)
	}
}

func TestLoad_source_jsonのないモジュールは従来どおり読み_結び付いていないと分かる(t *testing.T) {
	// .deb など .source.json を持たない導入は、鍵が結び付いていないまま従来どおり読む。
	tr := newTree(t)

	got, err := tr.loader().Load("clickhouse")
	if err != nil {
		t.Fatal(err)
	}
	if got.KeyBound {
		t.Errorf("KeyBound = true without .source.json")
	}
}

func TestLoad_壊れた_source_jsonは鍵を確かめられないので拒否する(t *testing.T) {
	tr := newTree(t)
	write(t, filepath.Join(filepath.Dir(tr.man), runtimemodule.SourceMetadataFile), []byte("{"), 0o644)

	if _, err := tr.loader().Load("clickhouse"); err == nil {
		t.Fatal("corrupt .source.json was accepted")
	}
}

func TestLoadAll_鍵の結び付きが崩れたエンジンだけが失敗する(t *testing.T) {
	tr := newTree(t)
	tr.writeSource("other-2026") // .source.json says another key installed it

	got := tr.loader().LoadAll()
	if len(got) != 1 || !errors.Is(got[0].Err, runtimemodule.ErrKeyNotBound) {
		t.Fatalf("LoadAll() = %+v, want clickhouse with ErrKeyNotBound", got)
	}
}
