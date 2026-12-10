package store_test

import (
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/store"
	csrstore "github.com/flightctl/flightctl/internal/store/certificatesigningrequest"
	"github.com/flightctl/flightctl/internal/store/selector"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
)

var _ = Describe("Enrollment credential filtering", func() {
	var suite *certificatePersistenceSuite
	BeforeEach(func() { suite = newCertificatePersistenceSuite() })

	It("When listing enrollment credentials it should only return CSRs for the configured signer", func() {
		provider := csrstore.NewCertificateSigningRequestStore(suite.DB, suite.Log, enrollmentSignerName)

		for _, signer := range []string{enrollmentSignerName, enrollmentSignerName, otherSignerName} {
			csr := newStoredCSR()
			csr.Spec.SignerName = signer
			_, err := provider.Create(suite.Ctx, suite.OrgID, &csr)
			Expect(err).NotTo(HaveOccurred())
		}

		all, err := provider.List(suite.Ctx, suite.OrgID, store.ListParams{})
		Expect(err).NotTo(HaveOccurred())
		Expect(all.Items).To(HaveLen(3))

		wantNames := make([]string, 0, 2)
		for _, csr := range all.Items {
			if csr.Spec.SignerName == enrollmentSignerName {
				wantNames = append(wantNames, lo.FromPtr(csr.Metadata.Name))
			}
		}

		filtered, err := provider.List(suite.Ctx, suite.OrgID, store.ListParams{
			FieldSelector: selector.NewFieldSelectorOrDie("enrollmentCredential=true"),
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(lo.Map(filtered.Items, func(csr domain.CertificateSigningRequest, _ int) string {
			return lo.FromPtr(csr.Metadata.Name)
		})).To(ConsistOf(wantNames))

		var indexName string
		Expect(suite.DB.Raw("SELECT indexname FROM pg_indexes WHERE tablename = 'certificate_signing_requests' AND indexname = 'idx_csr_org_signer_name'").Scan(&indexName).Error).To(Succeed())
		Expect(indexName).To(Equal("idx_csr_org_signer_name"))
	})

	It("When the configured enrollment signer is empty it should not return credentials", func() {
		provider := csrstore.NewCertificateSigningRequestStore(suite.DB, suite.Log, "")
		csr := newStoredCSR()
		csr.Spec.SignerName = ""
		_, err := provider.Create(suite.Ctx, suite.OrgID, &csr)
		Expect(err).NotTo(HaveOccurred())

		filtered, err := provider.List(suite.Ctx, suite.OrgID, store.ListParams{
			FieldSelector: selector.NewFieldSelectorOrDie("enrollmentCredential=true"),
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(filtered.Items).To(BeEmpty())
	})

	It("When selecting non-enrollment credentials it should return only other signers", func() {
		provider := csrstore.NewCertificateSigningRequestStore(suite.DB, suite.Log, enrollmentSignerName)
		for _, signer := range []string{enrollmentSignerName, otherSignerName} {
			csr := newStoredCSR()
			csr.Spec.SignerName = signer
			_, err := provider.Create(suite.Ctx, suite.OrgID, &csr)
			Expect(err).NotTo(HaveOccurred())
		}

		filtered, err := provider.List(suite.Ctx, suite.OrgID, store.ListParams{
			FieldSelector: selector.NewFieldSelectorOrDie("enrollmentCredential=false"),
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(filtered.Items).To(HaveLen(1))
		Expect(filtered.Items[0].Spec.SignerName).To(Equal(otherSignerName))
	})

	It("When the enrollment signer contains a bind placeholder it should still match", func() {
		signerName := "custom?enrollment"
		provider := csrstore.NewCertificateSigningRequestStore(suite.DB, suite.Log, signerName)
		csr := newStoredCSR()
		csr.Spec.SignerName = signerName
		_, err := provider.Create(suite.Ctx, suite.OrgID, &csr)
		Expect(err).NotTo(HaveOccurred())

		filtered, err := provider.List(suite.Ctx, suite.OrgID, store.ListParams{
			FieldSelector: selector.NewFieldSelectorOrDie("enrollmentCredential=true"),
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(filtered.Items).To(HaveLen(1))
		Expect(filtered.Items[0].Spec.SignerName).To(Equal(signerName))
	})

	It("When filtering and paginating it should paginate the filtered set", func() {
		provider := csrstore.NewCertificateSigningRequestStore(suite.DB, suite.Log, enrollmentSignerName)
		for _, signer := range []string{enrollmentSignerName, otherSignerName, enrollmentSignerName, otherSignerName, enrollmentSignerName} {
			csr := newStoredCSR()
			csr.Spec.SignerName = signer
			_, err := provider.Create(suite.Ctx, suite.OrgID, &csr)
			Expect(err).NotTo(HaveOccurred())
		}

		fieldSelector := selector.NewFieldSelectorOrDie("enrollmentCredential=true")
		first, err := provider.List(suite.Ctx, suite.OrgID, store.ListParams{FieldSelector: fieldSelector, Limit: 2})
		Expect(err).NotTo(HaveOccurred())
		Expect(first.Items).To(HaveLen(2))
		Expect(first.Metadata.Continue).NotTo(BeNil())

		cont, err := store.ParseContinueString(first.Metadata.Continue)
		Expect(err).NotTo(HaveOccurred())
		second, err := provider.List(suite.Ctx, suite.OrgID, store.ListParams{FieldSelector: fieldSelector, Limit: 2, Continue: cont})
		Expect(err).NotTo(HaveOccurred())
		Expect(second.Items).To(HaveLen(1))
		Expect(second.Metadata.Continue).To(BeNil())
	})
})
