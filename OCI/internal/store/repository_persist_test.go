package store
import (
	"fmt"
	"sync"
	"testing"
	"github.com/arkan/regproxy/internal/digest"
)
func TestConcurrentTagUpdatesPersistLatestIndex(t *testing.T) {
	dir:=t.TempDir()
	st,err:=Open(dir); if err!=nil {t.Fatalf("Open: %v",err)}
	repo,err:=st.Repository("docker.io/library/test"); if err!=nil {t.Fatalf("Repository: %v",err)}
	d:=digest.FromBytes([]byte("manifest"))
	const count=64
	var wg sync.WaitGroup
	errs:=make(chan error,count)
	for i:=0;i<count;i++ { wg.Add(1); go func(i int){defer wg.Done(); errs<-repo.Set(fmt.Sprintf("tag-%02d",i),d,"application/json")}(i) }
	wg.Wait(); close(errs)
	for err:=range errs { if err!=nil {t.Errorf("Set: %v",err)} }
	st.Flush()
	reopened,err:=Open(dir); if err!=nil {t.Fatalf("reopen: %v",err)}
	r2,err:=reopened.Repository("docker.io/library/test"); if err!=nil {t.Fatalf("Repository reopened: %v",err)}
	if got:=len(r2.TagNames()); got!=count {t.Fatalf("persisted tags=%d, want %d",got,count)}
}
