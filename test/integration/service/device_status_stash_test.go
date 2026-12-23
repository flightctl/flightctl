package service_test

import (
	api "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/domain"
	devicestore "github.com/flightctl/flightctl/internal/store/device"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
)

var _ = Describe("Device application summary stash", func() {
	var suite *ServiceTestSuite

	BeforeEach(func() {
		suite = NewServiceTestSuite()
		suite.Setup()
	})

	AfterEach(func() {
		suite.Teardown()
	})

	createDevice := func(name string) {
		GinkgoHelper()
		_, status := suite.Device.CreateDevice(suite.Ctx, suite.OrgID, api.Device{
			ApiVersion: api.DeviceAPIVersion,
			Kind:       api.DeviceKind,
			Metadata:   api.ObjectMeta{Name: lo.ToPtr(name)},
			Spec:       &api.DeviceSpec{},
		})
		Expect(status.Code).To(Equal(int32(201)), status.Message)
	}

	seedStash := func(name string) {
		GinkgoHelper()
		device, err := suite.DeviceStore.Get(suite.Ctx, suite.OrgID, name)
		Expect(err).ToNot(HaveOccurred())
		device.Status.Summary.Status = api.DeviceSummaryStatusOnline
		device.Status.Applications = []api.DeviceApplicationStatus{{
			Name: "app1", Status: api.ApplicationStatusRunning, AppType: api.AppTypeContainer,
			Ready: "1/1", Restarts: 0, Embedded: false,
		}}
		device.Status.ApplicationsSummary = api.DeviceApplicationsSummaryStatus{
			Status: api.ApplicationsSummaryStatusHealthy,
			Info:   lo.ToPtr("agent summary"),
		}
		device.Status.AgentStatusVersion = lo.ToPtr(int64(7))
		stash := &domain.ApplicationSummaryStash{
			Summary: &api.DeviceApplicationsSummaryStatus{
				Status: api.ApplicationsSummaryStatusHealthy,
				Info:   lo.ToPtr("agent summary"),
			},
			Version: lo.ToPtr(int64(7)),
		}
		_, _, err = suite.DeviceStore.UpdateStatus(suite.Ctx, suite.OrgID, device, nil,
			devicestore.WithApplicationSummaryStashValue(stash))
		Expect(err).ToNot(HaveOccurred())
	}

	expectStashPreserved := func(name string) {
		GinkgoHelper()
		_, stash, err := suite.DeviceStore.GetWithTimestampAndStash(suite.Ctx, suite.OrgID, name)
		Expect(err).ToNot(HaveOccurred())
		Expect(stash).ToNot(BeNil())
		Expect(stash.Summary).ToNot(BeNil())
		Expect(stash.Summary.Status).To(Equal(api.ApplicationsSummaryStatusHealthy))
		Expect(lo.FromPtr(stash.Summary.Info)).To(Equal("agent summary"))
		Expect(lo.FromPtr(stash.Version)).To(Equal(int64(7)))
	}

	It("When a user status write occurs it should preserve the stash", func() {
		deviceName := "stash-user-write"
		createDevice(deviceName)
		seedStash(deviceName)

		userStatus := api.NewDeviceStatus()
		userStatus.Summary.Status = api.DeviceSummaryStatusOnline
		userStatus.Applications = []api.DeviceApplicationStatus{{
			Name: "app1", Status: api.ApplicationStatusRunning, AppType: api.AppTypeContainer,
			Ready: "1/1", Restarts: 0, Embedded: false,
		}}
		userStatus.ApplicationsSummary = api.DeviceApplicationsSummaryStatus{
			Status: api.ApplicationsSummaryStatusDegraded,
			Info:   lo.ToPtr("user summary"),
		}
		_, status := suite.Device.ReplaceDeviceStatus(suite.Ctx, suite.OrgID, deviceName, api.Device{
			Metadata: api.ObjectMeta{Name: lo.ToPtr(deviceName)},
			Status:   &userStatus,
		}, false)
		Expect(status.Code).To(Equal(int32(200)), status.Message)
		expectStashPreserved(deviceName)

		// The preserved stash is restored once the device reconnects.
		Expect(suite.DeviceStore.Healthcheck(suite.Ctx, suite.OrgID, []string{deviceName})).To(Succeed())
		Expect(suite.Device.UpdateServerSideDeviceStatus(suite.Ctx, suite.OrgID, deviceName)).To(Succeed())
		device, err := suite.DeviceStore.Get(suite.Ctx, suite.OrgID, deviceName)
		Expect(err).ToNot(HaveOccurred())
		Expect(device.Status.ApplicationsSummary.Status).To(Equal(api.ApplicationsSummaryStatusHealthy))
		Expect(lo.FromPtr(device.Status.ApplicationsSummary.Info)).To(Equal("agent summary"))
		_, stash, err := suite.DeviceStore.GetWithTimestampAndStash(suite.Ctx, suite.OrgID, deviceName)
		Expect(err).ToNot(HaveOccurred())
		Expect(stash).To(BeNil())
	})

	It("When a user status patch occurs it should preserve the stash", func() {
		deviceName := "stash-user-patch"
		createDevice(deviceName)
		seedStash(deviceName)

		var value interface{} = map[string]interface{}{
			"status": string(api.ApplicationsSummaryStatusDegraded),
			"info":   "user summary",
		}
		patch := api.PatchRequest{{Op: "replace", Path: "/status/applicationsSummary", Value: &value}}
		_, status := suite.Device.PatchDeviceStatus(suite.Ctx, suite.OrgID, deviceName, patch, false)
		Expect(status.Code).To(Equal(int32(200)), status.Message)
		expectStashPreserved(deviceName)
	})
})
