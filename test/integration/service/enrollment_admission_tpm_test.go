package service_test

import (
	"context"
	"crypto"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"io"
	"time"

	pb "github.com/flightctl/flightctl/api/grpc/v1"
	"github.com/flightctl/flightctl/internal/api_server/agentserver"
	"github.com/flightctl/flightctl/internal/api_server/middleware"
	icrypto "github.com/flightctl/flightctl/internal/crypto"
	"github.com/flightctl/flightctl/internal/domain"
	policyservice "github.com/flightctl/flightctl/internal/service/enrollmentapprovalpolicy"
	"github.com/flightctl/flightctl/internal/service/enrollmentrequest"
	"github.com/flightctl/flightctl/internal/service/events"
	policystore "github.com/flightctl/flightctl/internal/store/enrollmentapprovalpolicy"
	enrollmentstore "github.com/flightctl/flightctl/internal/store/enrollmentrequest"
	"github.com/flightctl/flightctl/internal/store/model"
	"github.com/flightctl/flightctl/internal/tpm"
	"github.com/flightctl/flightctl/internal/util"
	"github.com/flightctl/flightctl/internal/worker_client"
	fcrypto "github.com/flightctl/flightctl/pkg/crypto"
	"github.com/flightctl/flightctl/pkg/queues"
	"github.com/google/go-tpm/tpm2"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
	"go.uber.org/mock/gomock"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	grpcstatus "google.golang.org/grpc/status"
)

type enrollmentTPMStream struct {
	pb.Enrollment_TPMChallengeServer
	ctx         context.Context
	requests    []*pb.AgentChallenge
	replies     []*pb.ServerChallenge
	beforeProof func()
}

func (s *enrollmentTPMStream) Context() context.Context { return s.ctx }

func (s *enrollmentTPMStream) Recv() (*pb.AgentChallenge, error) {
	if len(s.requests) == 0 {
		return nil, io.EOF
	}
	message := s.requests[0]
	s.requests = s.requests[1:]
	if message.GetChallengeResponse() != nil && s.beforeProof != nil {
		s.beforeProof()
	}
	return message, nil
}

func (s *enrollmentTPMStream) Send(message *pb.ServerChallenge) error {
	s.replies = append(s.replies, message)
	return nil
}

var _ = Describe("TPM enrollment re-evaluation", func() {
	DescribeTable("When enrollment TPM proof concludes it should record proof for the challenged CSR and trigger reevaluation", func(change string) {
		suite := NewServiceTestSuite()
		suite.Setup()
		DeferCleanup(suite.Teardown)
		ctx := util.WithOrganizationID(suite.Ctx, suite.OrgID)

		credential, status := suite.CertificateSigningRequest.CreateCertificateSigningRequest(ctx, suite.OrgID, CreateTestCSR())
		Expect(status.Code).To(Equal(int32(201)), status.Message)
		leaf, err := fcrypto.ParseCertificatePEM(*credential.Status.Certificate)
		Expect(err).NotTo(HaveOccurred())

		var request domain.EnrollmentRequest
		var simulatedTPM tpm.Session
		retryProof := change == "legacy" || change == "changed-credential"
		verified := change == "verified" || retryProof
		if verified {
			request, simulatedTPM = simulatedTPMRequest()
		} else {
			request = CreateTestER()
			_, key, err := fcrypto.NewKeyPair()
			Expect(err).NotTo(HaveOccurred())
			attestationKey := tpm2.Marshal(tpm2.New2B(tpm2.ECCSRKTemplate))
			tcg, err := tpm.BuildTCGCSRIDevID([]byte(request.Spec.Csr), "model", "serial", leaf.Raw, attestationKey, nil, nil, nil, key.(crypto.Signer))
			Expect(err).NotTo(HaveOccurred())
			request.Spec.Csr = base64.StdEncoding.EncodeToString(tcg)
		}
		request.Status = &domain.EnrollmentRequestStatus{
			EnrollmentCertificateName: credential.Metadata.Name,
			Conditions: []domain.Condition{{
				Type: domain.ConditionTypeEnrollmentRequestTPMVerified, Status: domain.ConditionStatusFalse, Reason: domain.TPMChallengeRequiredReason,
			}},
		}
		if retryProof || change == "quota" {
			request.Status.Conditions[0].Status = domain.ConditionStatusTrue
			request.Status.Conditions[0].Reason = domain.TPMChallengeSucceededReason
		}
		requests := enrollmentstore.NewEnrollmentRequestStore(suite.DB, suite.Log)
		created, err := requests.Create(ctx, suite.OrgID, &request)
		Expect(err).NotTo(HaveOccurred())
		name := *created.Metadata.Name
		if change == "changed-credential" {
			previous, status := suite.CertificateSigningRequest.CreateCertificateSigningRequest(ctx, suite.OrgID, CreateTestCSR())
			Expect(status.Code).To(Equal(int32(201)), status.Message)
			previousLeaf, err := fcrypto.ParseCertificatePEM(*previous.Status.Certificate)
			Expect(err).NotTo(HaveOccurred())
			Expect(suite.DB.WithContext(ctx).Model(&model.EnrollmentRequest{}).
				Where("org_id = ? AND name = ?", suite.OrgID, name).
				Update("tpm_credential_digest", icrypto.CertificateDigest(previousLeaf.Raw)).Error).To(Succeed())
		}

		producer := queues.NewMockQueueProducer(suite.ctrl)
		var queued []worker_client.EventWithOrgId
		producer.EXPECT().Enqueue(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, payload []byte, _ int64) error {
			var message worker_client.EventWithOrgId
			if err := json.Unmarshal(payload, &message); err != nil {
				return err
			}
			queued = append(queued, message)
			return nil
		}).AnyTimes()
		eventSvc := events.NewServiceHandler(suite.EventStore, worker_client.NewWorkerClient(producer, suite.Log), suite.Log)
		handler, err := enrollmentrequest.NewServiceHandler(requests, suite.DeviceStore, suite.CertificateSigningRequest, suite.caClient, suite.kvStore, eventSvc, suite.Log, nil, "", "", suite.EnrollmentHookPolicy, suite.NotifySecretsStore)
		Expect(err).NotTo(HaveOccurred())
		policyStore, err := policystore.NewStore(suite.DB, suite.Log)
		Expect(err).NotTo(HaveOccurred())
		validator, err := policyservice.NewCELExpressionValidator()
		Expect(err).NotTo(HaveOccurred())
		policies, err := policyservice.NewServiceHandler(policyStore, validator, suite.caClient.Cfg.DeviceEnrollmentSignerName, eventSvc, suite.Log)
		Expect(err).NotTo(HaveOccurred())
		policySpec := domain.EnrollmentApprovalPolicySpec{
			CertificateName: *credential.Metadata.Name, Enabled: true, MatchExpression: "true",
			RequireTPMVerification: verified || change == "quota",
			DeviceLabels:           map[string]string{},
		}
		if change == "quota" {
			policySpec.ApprovalLimit = lo.ToPtr(int32(0))
		}
		_, status = policies.CreateEnrollmentApprovalPolicy(ctx, suite.OrgID, domain.EnrollmentApprovalPolicy{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr("admission")}, Spec: policySpec,
		})
		Expect(status.Code).To(Equal(int32(201)), status.Message)
		if change == "legacy" {
			_, status = policies.CreateEnrollmentApprovalPolicy(ctx, suite.OrgID, domain.EnrollmentApprovalPolicy{
				Metadata: domain.ObjectMeta{Name: lo.ToPtr("at-capacity")},
				Spec: domain.EnrollmentApprovalPolicySpec{
					CertificateName: *credential.Metadata.Name, Enabled: true, MatchExpression: "true",
					ApprovalLimit: lo.ToPtr(int32(0)), DeviceLabels: map[string]string{},
				},
			})
			Expect(status.Code).To(Equal(int32(201)), status.Message)
		}
		queued = nil
		createdEvent := worker_client.EventWithOrgId{OrgId: suite.OrgID, Event: domain.Event{
			Reason: domain.EventReasonResourceCreated, InvolvedObject: domain.ObjectReference{Kind: domain.EnrollmentRequestKind, Name: name},
		}}
		if verified || change == "before" || change == "quota" {
			dispatchAdmissionEvent(ctx, suite, handler, createdEvent)
			pending, status := handler.GetEnrollmentRequest(ctx, suite.OrgID, name)
			Expect(status.Code).To(Equal(int32(200)), status.Message)
			Expect(pending.Status.Certificate).To(BeNil())
			Expect(domain.FindStatusCondition(pending.Status.Conditions, domain.ConditionTypeEnrollmentRequestApproved)).To(BeNil())
			if retryProof {
				Expect(domain.FindStatusCondition(pending.Status.Conditions, domain.ConditionTypeEnrollmentRequestAutoApprovalPending).Reason).To(Equal("TPMVerificationRequired"))
				Expect(domain.FindStatusCondition(pending.Status.Conditions, domain.ConditionTypeEnrollmentRequestTPMVerified)).To(HaveField("Reason", domain.TPMChallengeRequiredReason))
			}
			if change == "quota" {
				Expect(domain.FindStatusCondition(pending.Status.Conditions, domain.ConditionTypeEnrollmentRequestAutoApprovalPending)).To(HaveField("Reason", "PolicyApprovalLimitReached"))
				Expect(domain.FindStatusCondition(pending.Status.Conditions, domain.ConditionTypeEnrollmentRequestTPMVerified)).To(HaveField("Reason", domain.TPMChallengeSucceededReason))
				return
			}
		}

		cache, err := middleware.NewRedisEnrollmentCSRStatusCache(suite.kvStore, time.Minute)
		Expect(err).NotTo(HaveOccurred())
		auth, err := middleware.NewEnrollmentAuthMiddleware(suite.caClient, suite.CertificateSigningRequest, cache, suite.Log)
		Expect(err).NotTo(HaveOccurred())
		server, err := agentserver.NewAgentGrpcServer(suite.Log, suite.cfg, suite.caClient, handler, suite.Device, auth)
		Expect(err).NotTo(HaveOccurred())
		proof := &pb.ChallengeResponse{Secret: []byte("invalid proof")}
		stream := &enrollmentTPMStream{
			ctx: peer.NewContext(ctx, &peer.Peer{AuthInfo: credentials.TLSInfo{State: tls.ConnectionState{
				PeerCertificates: []*x509.Certificate{leaf}, VerifiedChains: [][]*x509.Certificate{{leaf}},
			}}}),
			requests: []*pb.AgentChallenge{
				{Payload: &pb.AgentChallenge_ChallengeRequest{ChallengeRequest: &pb.ChallengeRequest{EnrollmentRequestName: name}}},
				{Payload: &pb.AgentChallenge_ChallengeResponse{ChallengeResponse: proof}},
			},
		}
		stream.beforeProof = func() {
			switch change {
			case "verified", "legacy", "changed-credential":
				challenge := stream.replies[0].GetChallenge()
				proof.Secret, err = simulatedTPM.SolveChallenge(challenge.CredentialBlob, challenge.EncryptedSecret)
				Expect(err).NotTo(HaveOccurred())
			case "replaced":
				value := any(request.Spec.Csr + "\n")
				_, status := handler.PatchEnrollmentRequest(ctx, suite.OrgID, name, domain.PatchRequest{{Op: "replace", Path: "/spec/csr", Value: &value}})
				Expect(status.Code).To(Equal(int32(200)), status.Message)
				queued = nil
			case "rejected":
				_, status := handler.ApproveEnrollmentRequest(ctx, suite.OrgID, name, domain.EnrollmentRequestApproval{Approved: false})
				Expect(status.Code).To(Equal(int32(200)), status.Message)
				queued = nil
			case "revoked":
				_, status := suite.CertificateSigningRequest.RevokeCertificateSigningRequest(ctx, suite.OrgID, *credential.Metadata.Name, domain.EnrollmentCertificateRevocationRequest{Reason: "revoked during proof"})
				Expect(status.Code).To(Equal(int32(200)), status.Message)
			}
		}
		proofErr := server.TPMChallenge(stream)
		if change == "replaced" || change == "rejected" {
			Expect(grpcstatus.Code(proofErr)).To(Equal(codes.Aborted))
			Expect(stream.replies).To(HaveLen(1), "the agent should receive a retryable status without a failed-proof payload")
			current, status := handler.GetEnrollmentRequest(ctx, suite.OrgID, name)
			Expect(status.Code).To(Equal(int32(200)), status.Message)
			Expect(domain.FindStatusCondition(current.Status.Conditions, domain.ConditionTypeEnrollmentRequestTPMVerified).Reason).NotTo(Equal(domain.TPMChallengeFailedReason))
			Expect(queued).To(BeEmpty())
			if change == "rejected" {
				Expect(current.Status.Rejection).NotTo(BeNil())
				Expect(current.Status.Certificate).To(BeNil())
			}
			return
		}
		Expect(proofErr).NotTo(HaveOccurred())
		Expect(stream.replies).To(HaveLen(2))
		outcome := domain.TPMChallengeFailedReason
		if verified {
			Expect(stream.replies[1].GetSuccess()).NotTo(BeNil())
			outcome = domain.TPMChallengeSucceededReason
		} else {
			Expect(stream.replies[1].GetError()).NotTo(BeNil())
		}
		finished, status := handler.GetEnrollmentRequest(ctx, suite.OrgID, name)
		Expect(status.Code).To(Equal(int32(200)), status.Message)
		Expect(domain.FindStatusCondition(finished.Status.Conditions, domain.ConditionTypeEnrollmentRequestTPMVerified).Reason).To(Equal(outcome))
		Expect(queued).To(HaveLen(1))
		update := queued[0]
		Expect(update.OrgId).To(Equal(suite.OrgID))
		Expect(update.Event.Reason).To(Equal(domain.EventReasonResourceUpdated))
		Expect(update.Event.InvolvedObject).To(Equal(domain.ObjectReference{Kind: domain.EnrollmentRequestKind, Name: name}))

		if !verified {
			domain.SetStatusCondition(&finished.Status.Conditions, domain.Condition{
				Type: domain.ConditionTypeEnrollmentRequestTPMVerified, Status: domain.ConditionStatusTrue, Reason: domain.TPMChallengeSucceededReason,
			})
			finished, status = handler.ReplaceEnrollmentRequestStatus(ctx, suite.OrgID, name, *finished)
			Expect(status.Code).To(Equal(int32(200)), status.Message)
			Expect(domain.FindStatusCondition(finished.Status.Conditions, domain.ConditionTypeEnrollmentRequestTPMVerified).Reason).To(Equal(outcome))
		}

		if change == "after" {
			dispatchAdmissionEvent(ctx, suite, handler, createdEvent)
		}
		dispatchAdmissionEvent(ctx, suite, handler, update)
		dispatchAdmissionEvent(ctx, suite, handler, update)
		admitted, status := handler.GetEnrollmentRequest(ctx, suite.OrgID, name)
		Expect(status.Code).To(Equal(int32(200)), status.Message)
		saved, status := policies.GetEnrollmentApprovalPolicy(ctx, suite.OrgID, "admission")
		Expect(status.Code).To(Equal(int32(200)), status.Message)
		if change == "revoked" {
			Expect(admitted.Status.Certificate).To(BeNil())
			Expect(domain.FindStatusCondition(admitted.Status.Conditions, domain.ConditionTypeEnrollmentRequestAutoApprovalPending)).To(HaveField("Reason", "EnrollmentCredentialInvalid"))
			Expect(saved.Status.EnrollmentCount).To(BeZero())
		} else {
			Expect(admitted.Status.Certificate).NotTo(BeNil())
			Expect(saved.Status.EnrollmentCount).To(Equal(int64(1)))
		}
		if verified {
			By("reporting stale pending status after the verified request is approved")
			proof := *domain.FindStatusCondition(finished.Status.Conditions, domain.ConditionTypeEnrollmentRequestTPMVerified)
			finished.Status.Conditions = []domain.Condition{
				{Type: domain.ConditionTypeEnrollmentRequestTPMVerified, Status: domain.ConditionStatusFalse, Reason: domain.TPMChallengeFailedReason},
				{Type: domain.ConditionTypeEnrollmentRequestAutoApprovalPending, Status: domain.ConditionStatusTrue, Reason: "TPMVerificationRequired"},
			}
			updated, status := handler.ReplaceEnrollmentRequestStatus(ctx, suite.OrgID, name, *finished)
			Expect(status.Code).To(Equal(int32(200)), status.Message)
			persisted, status := handler.GetEnrollmentRequest(ctx, suite.OrgID, name)
			Expect(status.Code).To(Equal(int32(200)), status.Message)
			for _, result := range []*domain.EnrollmentRequest{updated, persisted} {
				Expect(domain.FindStatusCondition(result.Status.Conditions, domain.ConditionTypeEnrollmentRequestTPMVerified)).To(Equal(&proof))
				Expect(domain.FindStatusCondition(result.Status.Conditions, domain.ConditionTypeEnrollmentRequestAutoApprovalPending)).To(BeNil())
				Expect(result.Status.Approval).To(Equal(admitted.Status.Approval))
			}
		}
	}, Entry("when the create event is delivered before definitive challenge failure", "before"),
		Entry("when the create event is delivered after definitive challenge failure", "after"),
		Entry("when a verified TPM challenge unlocks a TPM-required policy", "verified"),
		Entry("when an older request already has an unbound success condition", "legacy"),
		Entry("when the previous challenge used a different enrollment leaf", "changed-credential"),
		Entry("when the TPM policy has no quota for another approval", "quota"),
		Entry("when the enrollment CSR changes during the challenge", "replaced"),
		Entry("when the enrollment request is rejected during the challenge", "rejected"),
		Entry("when the issuing credential is revoked during the challenge", "revoked"))
})
