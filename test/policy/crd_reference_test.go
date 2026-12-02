package policy_test

import (
	"os"
	"path/filepath"
	"regexp"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("the CRD reference", func() {
	It("prints every number without an exponent", func() {
		doc, err := os.ReadFile(filepath.Join(repoRoot, "docs", "crd-reference.md"))
		Expect(err).NotTo(HaveOccurred())
		Expect(regexp.MustCompile(`[0-9]e[+-][0-9]`).FindAllString(string(doc), -1)).To(BeEmpty())
	})
})
