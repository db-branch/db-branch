package plugin

import (
	"os/user"
	"testing"
)

func TestLookupCredential_補助グループを持たせずrootは拒否する(t *testing.T) {
	cur, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	if cur.Uid == "0" {
		t.Skip("running as root: the current user is not a usable service account")
	}
	cred, err := lookupCredential(cur.Username)
	if err != nil {
		t.Fatal(err)
	}
	if cred.NoSetGroups || len(cred.Groups) != 0 {
		t.Errorf("Credential = %+v: the module would keep the agent's supplementary groups", cred)
	}
	if _, err := lookupCredential("root"); err == nil {
		t.Error("root was accepted as the service account")
	}
	if _, err := lookupCredential("no-such-account-db-branch"); err == nil {
		t.Error("an unknown account was accepted")
	}
}

func TestLookupCredential_dbBranchはサービスユーザーとして引ける形の名前(t *testing.T) {
	// 名前そのものは引数で渡される: "db-branch" が実在しない環境ではエラーになり、rootにはならない。
	if cred, err := lookupCredential("db-branch-test-no-such"); err == nil {
		t.Errorf("unknown account resolved to %+v", cred)
	}
}
