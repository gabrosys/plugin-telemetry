package export

import (
	"runtime"
	"unsafe"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/gabrosys/plugin-telemetry/internal/selfmetrics"
)

// heapAlloc is the heap in use; the second GC empties the sync.Pool victim caches.
func heapAlloc() uint64 {
	runtime.GC()
	runtime.GC()
	var s runtime.MemStats
	runtime.ReadMemStats(&s)
	return s.HeapAlloc
}

var _ = Describe("The event queue's backing array", Serial, func() {
	It("keeps no sent slot after a partial export and a refill", func() {
		const slot = int(unsafe.Sizeof(EventRecord{}))
		records := func(n int) []EventRecord {
			recs := make([]EventRecord, n)
			for i := range recs {
				recs[i].Size = 1
			}
			return recs
		}
		q := NewEventQueue(1<<20, selfmetrics.NewStats())
		before := heapAlloc()
		Expect(q.Enqueue(records(10000))).To(BeTrue())

		q.remove(6000)
		Expect(q.head()).To(HaveLen(4000))
		// At most the 4000 queued slots and a quarter more, plus 64 KiB of noise.
		Expect(int(heapAlloc() - before)).To(BeNumerically("<=", 5000*slot+64<<10))

		Expect(q.Enqueue(records(1000))).To(BeTrue())
		Expect(q.head()).To(HaveLen(5000))
		Expect(int(heapAlloc() - before)).To(BeNumerically("<=", 5000*slot+64<<10))
		runtime.KeepAlive(q)
	})
})
