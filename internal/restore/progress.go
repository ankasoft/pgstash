package restore

import (
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ankasoft/pgstash/internal/fsutil"
	"github.com/ankasoft/pgstash/internal/repo"
)

// ProgressMessage is the log message that says how much was downloaded.
const ProgressMessage = "downloaded"

const progressEvery = 10 * time.Second

// reportProgress returns a repository that logs how much is read from it.
func reportProgress(r *repo.Repo, total int64, log *slog.Logger) (_ *repo.Repo, stop func()) {
	var n atomic.Int64
	own := *r
	own.OnRead = func(k int) { n.Add(int64(k)) }
	quit := make(chan struct{})
	go func() {
		t := time.NewTicker(progressEvery)
		defer t.Stop()
		last := int64(0)
		for {
			select {
			case <-quit:
				return
			case <-t.C:
			}
			if now := n.Load(); now != last {
				last = now
				log.Info(ProgressMessage, "so_far", fsutil.Size(now), "of", fsutil.Size(total), "bytes", now, "total", total)
			}
		}
	}()
	return &own, sync.OnceFunc(func() { close(quit) })
}
