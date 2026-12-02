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

	It("counts its unused slots in its bytes and refuses a record they push over the cap", func() {
		const slot = int(unsafe.Sizeof(EventRecord{}))
		records := func(n, size int) []EventRecord {
			recs := make([]EventRecord, n)
			for i := range recs {
				recs[i].Size = size
			}
			return recs
		}
		q := NewEventQueue(10000*slot, selfmetrics.NewStats())
		before := heapAlloc()
		Expect(q.Enqueue(records(8000, slot))).To(BeTrue())
		// The array grows to 10000 slots: 9000 queued and 1000 spare.
		Expect(q.Enqueue(records(1000, slot))).To(BeTrue())
		q.remove(1000)
		Expect(q.head()).To(HaveLen(8000))
		Expect(q.held()).To(Equal(10000 * slot))
		Expect(int(heapAlloc() - before)).To(BeNumerically("<=", q.held()+64<<10))

		Expect(q.Enqueue(records(1, slot))).To(BeTrue())
		Expect(q.Enqueue(records(1, 2*slot))).To(BeFalse())
		Expect(q.held()).To(BeNumerically("<=", 10000*slot))
		runtime.KeepAlive(q)
	})
})
