package pg_test

import (
	"time"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/utils/clock"

	"github.com/gabrosys/plugin-telemetry/internal/pg"
)

var _ = Describe("Pool.Close", func() {
	It("ends a wait for a slot at once with ErrPoolClosed", func(ctx SpecContext) {
		pool := pg.NewPool(pg.Config{Host: "localhost", User: "monitor"}, 1, clock.RealClock{}, logr.Logger{}, 0)
		pool.TakeSlot()

		done := make(chan error, 1)
		go func() {
			defer GinkgoRecover()
			_, _, err := pool.AcquireWithin(ctx, "app", time.Minute)
			done <- err
		}()
		Consistently(done, 200*time.Millisecond).ShouldNot(Receive())

		pool.Close()
		var err error
		Eventually(done, 2*time.Second).Should(Receive(&err))
		Expect(err).To(MatchError(pg.ErrPoolClosed))
	})
})
