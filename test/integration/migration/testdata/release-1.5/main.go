// Command release-1.5 fills a database with the schema and the resources of
// release-1.5, for the dump ../release-1.5.sql.gz, and writes what that release
// sends to the agents of its devices to ../release-1.5.rendered.json. The
// database must be empty except for the extension pg_trgm. The command uses the
// code of that release, so it must be built in a checkout of it:
//
//	git worktree add /tmp/release-1.5 origin/release-1.5
//	cp -r test/integration/migration/testdata/release-1.5 /tmp/release-1.5/cmd/fill
//	cd /tmp/release-1.5 && go run ./cmd/fill <port> <database> > release-1.5.rendered.json
//	pg_dump --inserts --rows-per-insert=100 --no-owner --no-privileges --no-comments <database> |
//	    grep -v -e '^\\' -e '^SET ' -e '^SELECT pg_catalog.set_config' | gzip -9n
package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	_ "embed"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"log"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"time"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	convertv1beta1 "github.com/flightctl/flightctl/internal/api/convert/v1beta1"
	"github.com/flightctl/flightctl/internal/api_server/middleware"
	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/internal/consts"
	"github.com/flightctl/flightctl/internal/domain"
	imagebuilderstore "github.com/flightctl/flightctl/internal/imagebuilder_api/store"
	"github.com/flightctl/flightctl/internal/migration"
	deviceservice "github.com/flightctl/flightctl/internal/service/device"
	"github.com/flightctl/flightctl/internal/store"
	authproviderstore "github.com/flightctl/flightctl/internal/store/authprovider"
	catalogstore "github.com/flightctl/flightctl/internal/store/catalog"
	csrstore "github.com/flightctl/flightctl/internal/store/certificatesigningrequest"
	devicestore "github.com/flightctl/flightctl/internal/store/device"
	policystore "github.com/flightctl/flightctl/internal/store/enrollmentapprovalpolicy"
	hookstore "github.com/flightctl/flightctl/internal/store/enrollmenthookpolicy"
	erstore "github.com/flightctl/flightctl/internal/store/enrollmentrequest"
	eventstore "github.com/flightctl/flightctl/internal/store/event"
	fleetstore "github.com/flightctl/flightctl/internal/store/fleet"
	mappingstore "github.com/flightctl/flightctl/internal/store/labelsyncmapping"
	"github.com/flightctl/flightctl/internal/store/model"
	organizationstore "github.com/flightctl/flightctl/internal/store/organization"
	repositorystore "github.com/flightctl/flightctl/internal/store/repository"
	resourcesyncstore "github.com/flightctl/flightctl/internal/store/resourcesync"
	templateversionstore "github.com/flightctl/flightctl/internal/store/templateversion"
	agenttransport "github.com/flightctl/flightctl/internal/transport/agent/v1beta1"
	"github.com/flightctl/flightctl/internal/util"
	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
	"gorm.io/gorm"
	"sigs.k8s.io/yaml"
)

//go:embed resources.yaml
var resources string

//go:embed rows.sql
var rows string

func main() {
	port, err := strconv.ParseUint(os.Args[1], 10, 16)
	check(err)
	cfg := config.NewDefault()
	cfg.Database.Hostname, cfg.Database.Port, cfg.Database.Name = "localhost", uint(port), os.Args[2]
	cfg.Database.MigrationUser = "postgres"
	cfg.Database.MigrationPassword = os.Getenv("FLIGHTCTL_POSTGRESQL_MASTER_PASSWORD")
	if cfg.Database.MigrationPassword == "" {
		// Local test default; the integration harness sets the variable.
		cfg.Database.MigrationPassword = "adminpass"
	}
	logger := logrus.New()
	logger.SetLevel(logrus.WarnLevel)
	db, err := store.InitMigrationDB(cfg, logger)
	check(err)
	ctx := store.WithBypassSpanCheck(context.Background())
	db = db.WithContext(ctx)
	signer := cfg.CA.DeviceEnrollmentSignerName
	check(migration.Run(ctx, db, logger, false, signer))

	responses := map[string]json.RawMessage{}
	for _, name := range []string{"first", "second"} {
		org := uuid.NewSHA1(uuid.NameSpaceDNS, []byte(name))
		_, err := organizationstore.NewOrganizationStore(db).Create(ctx, &model.Organization{ID: org, ExternalID: name, DisplayName: name})
		check(err)
		certificate, key := selfSigned(name)
		manifest := strings.NewReplacer(
			"@ORGANIZATION@", name,
			"@CERTIFICATE@", indented(certificate), "@CERTIFICATE_BASE64@", base64Of(certificate),
			"@REQUEST@", indented(request(key)), "@REQUEST_BASE64@", base64Of(request(key)),
		).Replace(resources)
		create := creators(ctx, db, logger, org, signer)
		for _, document := range strings.Split(manifest, "\n---\n") {
			var resource struct{ Kind string }
			check(yaml.Unmarshal([]byte(document), &resource))
			if err := create[resource.Kind]([]byte(document)); err != nil {
				log.Fatalf("%s: %v\n%s", resource.Kind, err, document)
			}
		}
		check(db.Exec(strings.ReplaceAll(rows, "@ORG@", org.String())).Error)
		for _, device := range []string{"member", "standalone"} {
			responses[name+"/"+device] = rendered(ctx, db, logger, org, device)
		}
	}
	output := json.NewEncoder(os.Stdout)
	output.SetIndent("", "  ")
	check(output.Encode(responses))
}

// rendered returns the response for an agent that asks for its rendered device.
func rendered(ctx context.Context, db *gorm.DB, logger *logrus.Logger, org uuid.UUID, device string) []byte {
	devices := deviceservice.NewDeviceServiceHandler(devicestore.NewDeviceStore(db, logger), nil, nil, nil, nil, "", logger)
	handler := agenttransport.NewAgentTransportHandler(devices, nil, nil, convertv1beta1.NewConverter(), nil, logger)
	ctx = context.WithValue(util.WithOrganizationID(ctx, org), consts.IdentityCtxKey, middleware.NewAgentIdentity(device, org.String(), device, time.Time{}))
	response := httptest.NewRecorder()
	handler.GetRenderedDevice(response, httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx), device, api.GetRenderedDeviceParams{})
	if response.Code != http.StatusOK {
		log.Fatalf("rendered device %s: %d %s", device, response.Code, response.Body)
	}
	return response.Body.Bytes()
}

func creators(ctx context.Context, db *gorm.DB, logger logrus.FieldLogger, org uuid.UUID, signer string) map[string]func([]byte) error {
	policies, err := policystore.NewStore(db, logger)
	check(err)
	return map[string]func([]byte) error{
		"Repository":           with(ctx, org, repositorystore.NewRepositoryStore(db, logger).Create),
		"ResourceSync":         with(ctx, org, resourcesyncstore.NewResourceSyncStore(db, logger).Create),
		"Fleet":                with(ctx, org, fleetstore.NewFleetStore(db, logger).Create),
		"TemplateVersion":      with(ctx, org, templateversionstore.NewTemplateVersionStore(db, logger).Create),
		"Catalog":              with(ctx, org, catalogstore.NewCatalogStore(db, logger).Create),
		"EnrollmentRequest":    with(ctx, org, erstore.NewEnrollmentRequestStore(db, logger).Create),
		"EnrollmentHookPolicy": with(ctx, org, hookstore.NewStore(db, logger).Create),
		"LabelSyncMapping":     with(ctx, org, mappingstore.NewStore(db, logger).Create),
		"AuthProvider":         with(ctx, org, authproviderstore.NewAuthProviderStore(db, logger).Create),
		"ImageBuild":           with(ctx, org, imagebuilderstore.NewImageBuildStore(db, logger).Create),
		"ImageExport":          with(ctx, org, imagebuilderstore.NewImageExportStore(db, logger).Create),
		"ImagePromotion":       with(ctx, org, imagebuilderstore.NewImagePromotionStore(db, logger).Create),
		"CertificateSigningRequest": with(ctx, org,
			csrstore.NewCertificateSigningRequestStore(db, logger, signer).Create),
		"EnrollmentApprovalPolicy": with(ctx, org, func(ctx context.Context, org uuid.UUID, policy *domain.EnrollmentApprovalPolicy) (*domain.EnrollmentApprovalPolicy, error) {
			created, _, _, err := policies.Mutate(ctx, org, *policy.Metadata.Name, func(mutation store.ResourceMutation[domain.EnrollmentApprovalPolicy]) error {
				mutation.SetResource(policy)
				return nil
			})
			return created, err
		}),
		"CatalogItem": with(ctx, org, func(ctx context.Context, org uuid.UUID, item *domain.CatalogItem) (*domain.CatalogItem, error) {
			return catalogstore.NewCatalogStore(db, logger).CreateItem(ctx, org, item.Metadata.Catalog, item)
		}),
		"Device": with(ctx, org, func(ctx context.Context, org uuid.UUID, device *domain.Device) (*domain.Device, error) {
			return devicestore.NewDeviceStore(db, logger).Create(ctx, org, device, nil)
		}),
		"Event": with(ctx, org, func(ctx context.Context, org uuid.UUID, event *domain.Event) (*domain.Event, error) {
			return event, eventstore.NewEventStore(db, logger).Create(ctx, org, event)
		}),
	}
}

func with[T any](ctx context.Context, org uuid.UUID, create func(context.Context, uuid.UUID, *T) (*T, error)) func([]byte) error {
	return func(document []byte) error {
		var resource T
		if err := yaml.UnmarshalStrict(document, &resource); err != nil {
			return err
		}
		_, err := create(ctx, org, &resource)
		return err
	}
}

func selfSigned(name string) ([]byte, *ecdsa.PrivateKey) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	check(err)
	template := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: name}, NotAfter: time.Now().AddDate(10, 0, 0)}
	der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	check(err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), key
}

func request(key *ecdsa.PrivateKey) []byte {
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: "edge"}}, key)
	check(err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der})
}

func indented(text []byte) string {
	return strings.TrimSpace(string(bytes.ReplaceAll(text, []byte("\n"), []byte("\n    "))))
}

func base64Of(text []byte) string {
	encoded, err := yaml.Marshal(text)
	check(err)
	return strings.TrimSpace(string(encoded))
}

func check(err error) {
	if err != nil {
		log.Fatal(fmt.Errorf("fill database: %w", err))
	}
}
