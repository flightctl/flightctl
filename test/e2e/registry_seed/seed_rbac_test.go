package registry_seed_test

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/test/e2e/infra"
	"github.com/flightctl/flightctl/test/e2e/infra/setup"
	"github.com/flightctl/flightctl/test/harness/e2e"
	"github.com/flightctl/flightctl/test/login"
	"github.com/flightctl/flightctl/test/util"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
)

var _ = Describe("Seed RBAC parity", Label(seedLabel), Serial, func() {
	BeforeEach(func() {
		if !infra.IsQuadletEnvironment() {
			infra.SkipIfNotK8s("the installation Secret source is a Helm deployment capability")
		}
	})

	It("keeps the seed origin server-managed", func(ctx SpecContext) {
		seedSrc, seedErr := seedSourceForEnvironment()
		if errors.Is(seedErr, errNoSeedSource) {
			Skip(seedSourceSkipReason)
		}
		Expect(seedErr).NotTo(HaveOccurred(), "read the installation seed source")
		source := seedSrc
		endpoint := registry.Authenticated

		By("Seeding the default organization")
		Expect(deleteInstallationSeeds(harness)).To(Succeed())
		document, err := dockerAuthDocument(map[string]seedCredential{
			endpoint.HostPort: {Username: endpoint.Username, Password: endpoint.Password},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(updateInstallationSource(ctx, source, document)).To(Succeed())
		Expect(configureSeeding(true, []string{endpoint.HostPort})).To(Succeed())
		seed, err := waitForSeed(ctx, harness, endpoint.HostPort)
		Expect(err).NotTo(HaveOccurred())

		By("Rejecting a new Repository that forges the origin annotation")
		forged := seed
		forgedName := "forged-" + harness.GetTestIDFromContext()
		forged.Metadata.Name = &forgedName
		forged.Metadata.ResourceVersion = nil
		resp, err := harness.Client.CreateRepositoryWithResponse(harness.Context, forged)
		Expect(err).NotTo(HaveOccurred())
		Expect(resp.StatusCode()).To(Equal(http.StatusBadRequest), "forging the origin annotation must be rejected: %s", resp.Body)

		By("Rejecting a seed update that changes the origin annotation")
		annotated := seed
		annotated.Metadata.Annotations = &map[string]string{v1beta1.RepositoryAnnotationInstallationSeed: "forged.example.com"}
		Expect(replaceSeedRepository(harness, annotated)).To(MatchError(ContainSubstring("400")))

		By("Preserving the origin through an update that omits it")
		unmarked := seed
		unmarked.Metadata.Annotations = nil
		Expect(replaceSeedRepository(harness, unmarked)).To(Succeed())
		preserved, err := waitForSeed(ctx, harness, endpoint.HostPort)
		Expect(err).NotTo(HaveOccurred())
		Expect(seedCheck(preserved, endpoint.HostPort)).To(Succeed(), "the origin annotation must survive updates")

		By("Allowing credential rotation under the origin guard")
		Expect(rotateSeedCredential(harness, endpoint.HostPort, endpoint.AlternateUsername, endpoint.AlternatePassword)).To(Succeed())
		rotated, err := waitForSeed(ctx, harness, endpoint.HostPort)
		Expect(err).NotTo(HaveOccurred())
		Expect(seedCheck(rotated, endpoint.HostPort)).To(Succeed())
	})

	It("applies the same role rules to seeded and ordinary Repositories", func(ctx SpecContext) {
		if infra.DetectEnvironment() == infra.EnvironmentKind {
			Skip("role identities require OpenShift or Quadlet user provisioning; the kind identity provider only has the admin service account")
		}
		seedSrc, seedErr := seedSourceForEnvironment()
		if errors.Is(seedErr, errNoSeedSource) {
			Skip(seedSourceSkipReason)
		}
		Expect(seedErr).NotTo(HaveOccurred(), "read the installation seed source")
		source := seedSrc
		providers := setup.GetDefaultProviders()
		endpoint := registry.Authenticated

		// On OpenShift an identity only reaches organizations backed by projects it
		// can see, so the parity checks run in a dedicated organization with role
		// bindings for each user; the login then auto-selects it as their only org.
		parityOrgID := ""
		if !infra.IsQuadletEnvironment() {
			By("Creating a dedicated organization with role bindings for each user")
			orgName := "seed-parity-" + harness.GetTestIDFromContext()
			Expect(providers.RBAC.CreateOrganization(ctx, orgName)).To(Succeed())
			DeferCleanup(func(cleanupCtx SpecContext) error {
				return providers.RBAC.DeleteOrganization(cleanupCtx, orgName)
			}, NodeTimeout(util.TIMEOUT))
			for _, role := range seedRoleUsers() {
				flightctlRole := "flightctl-" + role.name + "-" + providers.Infra.GetExternalNamespace()
				Expect(providers.RBAC.CreateRoleBinding(ctx, &infra.RoleBindingSpec{
					Name:      "seed-parity-view-" + role.username,
					Namespace: orgName,
					RoleKind:  "ClusterRole",
					RoleName:  "view",
					Subject:   role.username,
				})).To(Succeed())
				Expect(providers.RBAC.CreateRoleBinding(ctx, &infra.RoleBindingSpec{
					Name:      "seed-parity-" + role.name,
					Namespace: orgName,
					RoleKind:  "ClusterRole",
					RoleName:  flightctlRole,
					Subject:   role.username,
				})).To(Succeed())
			}
			_, err := login.LoginToAPIWithTokenWithRetry(harness, util.TIMEOUT)
			Expect(err).NotTo(HaveOccurred())
			orgID, err := waitForOrganizationID(ctx, harness, orgName)
			Expect(err).NotTo(HaveOccurred())
			parityOrgID = orgID
			Expect(switchOrganization(harness, orgID)).To(Succeed())
		}

		By("Seeding the organization")
		Expect(deleteInstallationSeeds(harness)).To(Succeed())
		document, err := dockerAuthDocument(map[string]seedCredential{
			endpoint.HostPort: {Username: endpoint.Username, Password: endpoint.Password},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(updateInstallationSource(ctx, source, document)).To(Succeed())
		Expect(configureSeeding(true, []string{endpoint.HostPort})).To(Succeed())
		_, err = waitForSeed(ctx, harness, endpoint.HostPort)
		Expect(err).NotTo(HaveOccurred())

		for _, role := range seedRoleUsers() {
			By("Verifying role parity for " + role.name)
			ordinaryName := "parity-" + role.name + "-" + harness.GetTestIDFromContext()
			Expect(createSeedOCIRepository(harness, ordinaryName, endpoint.HostPort)).To(Succeed())
			Expect(login.Login(harness, role.username, role.password)).To(Succeed())
			// The CLI auto-selects the first listed organization on login, which
			// may differ from the parity organization on clusters where the role
			// user can see more than one. Restore it so the checks run in the
			// intended organization.
			if parityOrgID != "" {
				Expect(harness.SetCurrentOrganization(parityOrgID)).To(Succeed())
			}
			DeferCleanup(func() error {
				_, err := login.LoginToAPIWithToken(harness)
				return err
			})

			for _, target := range []string{endpoint.HostPort, ordinaryName} {
				name, err := seedRepositoryName(harness, target)
				Expect(err).NotTo(HaveOccurred())

				if role.viewer {
					repo, err := harness.GetRepository(name)
					Expect(err).NotTo(HaveOccurred(), "read-only must read the seeded and ordinary Repository alike")
					spec, err := repo.Spec.AsOciRepoSpec()
					Expect(err).NotTo(HaveOccurred())
					dockerAuth, err := spec.OciAuth.AsDockerAuth()
					Expect(err).NotTo(HaveOccurred())
					Expect(dockerAuth.Password).To(Equal(v1beta1.MaskedValuePlaceholder))
				}

				rotateErr := rotateSeedNamedCredential(harness, name, "rotated-user", "rotated-password")
				if role.viewer {
					Expect(rotateErr).To(MatchError(ContainSubstring("403")), "read-only mutation must be denied for %s", name)
				} else {
					Expect(rotateErr).NotTo(HaveOccurred(), "management roles must rotate the seeded and ordinary Repository alike")
				}
			}

			_, err = login.LoginToAPIWithToken(harness)
			Expect(err).NotTo(HaveOccurred())
			if parityOrgID != "" {
				Expect(harness.SetCurrentOrganization(parityOrgID)).To(Succeed())
			}
		}
	})
})

// seedRole describes one role identity used for the parity matrix.
type seedRole struct {
	name     string
	username string
	password string
	viewer   bool
}

// seedRoleUsers returns the built-in role identities of the prepared environment,
// matching the users the multi-organization suite provisions.
func seedRoleUsers() []seedRole {
	if infra.IsQuadletEnvironment() {
		return []seedRole{
			{name: "operator", username: "multiorg-operator", password: "multiorg-operator"},
			{name: "viewer", username: "multiorg-viewer", password: "multiorg-viewer", viewer: true},
		}
	}
	return []seedRole{
		{name: "operator", username: "operator", password: "operator"},
		{name: "viewer", username: "viewer", password: "viewer", viewer: true},
	}
}

// seedRepositoryName resolves the seed Repository name for a seeded registry,
// or passes through an ordinary Repository name.
func seedRepositoryName(h *e2e.Harness, seededRegistryOrName string) (string, error) {
	seeds, err := installationSeeds(h)
	if err != nil {
		return "", err
	}
	if seed, ok := seeds[seededRegistryOrName]; ok {
		return lo.FromPtr(seed.Metadata.Name), nil
	}
	return seededRegistryOrName, nil
}

// createSeedOCIRepository creates an ordinary delivery-enabled OCI Repository.
func createSeedOCIRepository(h *e2e.Harness, name, host string) error {
	auth := &v1beta1.OciAuth{}
	if err := auth.FromDockerAuth(v1beta1.DockerAuth{AuthType: v1beta1.Docker, Username: "parity-user", Password: "parity-password"}); err != nil {
		return fmt.Errorf("encode parity credential: %w", err)
	}
	spec := v1beta1.OciRepoSpec{
		Type:             v1beta1.OciRepoSpecTypeOci,
		Registry:         host,
		AccessMode:       lo.ToPtr(v1beta1.Read),
		DevicePullAccess: lo.ToPtr(true),
		OciAuth:          auth,
	}
	newSpec := v1beta1.RepositorySpec{}
	if err := newSpec.FromOciRepoSpec(spec); err != nil {
		return fmt.Errorf("encode Repository spec: %w", err)
	}
	return h.CreateRepository(newSpec, v1beta1.ObjectMeta{Name: &name})
}

// rotateSeedNamedCredential replaces the credential of the named Repository.
func rotateSeedNamedCredential(h *e2e.Harness, name, username, password string) error {
	repo, err := h.GetRepository(name)
	if err != nil {
		return err
	}
	spec, err := repo.Spec.AsOciRepoSpec()
	if err != nil {
		return fmt.Errorf("decode Repository spec: %w", err)
	}
	auth := &v1beta1.OciAuth{}
	if err := auth.FromDockerAuth(v1beta1.DockerAuth{AuthType: v1beta1.Docker, Username: username, Password: password}); err != nil {
		return fmt.Errorf("encode rotated credential: %w", err)
	}
	spec.OciAuth = auth
	newSpec := v1beta1.RepositorySpec{}
	if err := newSpec.FromOciRepoSpec(spec); err != nil {
		return fmt.Errorf("encode Repository spec: %w", err)
	}
	repo.Spec = newSpec
	return replaceSeedRepository(h, *repo)
}
