package agent

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPreflightRequiresMountHelperAndNFSv4KernelSupport(t *testing.T) {
	root:=t.TempDir()
	if _,err:=Preflight(root);err==nil { t.Fatal("accepted node without mount.nfs") }
	if err:=os.MkdirAll(filepath.Join(root,"sbin"),0o755);err!=nil{t.Fatal(err)}
	if err:=os.WriteFile(filepath.Join(root,"sbin","mount.nfs"),[]byte("helper"),0o755);err!=nil{t.Fatal(err)}
	if err:=os.MkdirAll(filepath.Join(root,"proc"),0o755);err!=nil{t.Fatal(err)}
	if err:=os.WriteFile(filepath.Join(root,"proc","filesystems"),[]byte("nodev\tnfs4\n"),0o644);err!=nil{t.Fatal(err)}
	result,err:=Preflight(root);if err!=nil{t.Fatal(err)}
	if !result.NFSv4 || result.MountHelper=="" { t.Fatalf("result=%#v",result) }
}
