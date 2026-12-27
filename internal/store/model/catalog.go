package model

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strconv"
	"time"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/flterrors"
	"github.com/flightctl/flightctl/internal/store/selector"
	"github.com/flightctl/flightctl/internal/util"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"gorm.io/gorm"
)

// Catalog represents a catalog source configuration in the database.
type Catalog struct {
	Resource

	// The desired state, stored as opaque JSON object.
	Spec *JSONField[domain.CatalogSpec] `gorm:"type:jsonb"`

	// The last reported state, stored as opaque JSON object.
	Status *JSONField[domain.CatalogStatus] `gorm:"type:jsonb"`
}

func (c *Catalog) String() string {
	val, _ := json.Marshal(c)
	return string(val)
}

func NewCatalogFromApiResource(resource *domain.Catalog) (*Catalog, error) {
	if resource == nil || resource.Metadata.Name == nil {
		return &Catalog{}, nil
	}

	status := domain.CatalogStatus{Conditions: []domain.Condition{}}
	if resource.Status != nil {
		status = *resource.Status
	}
	var resourceVersion *int64
	if resource.Metadata.ResourceVersion != nil {
		i, err := strconv.ParseInt(lo.FromPtr(resource.Metadata.ResourceVersion), 10, 64)
		if err != nil {
			return nil, flterrors.ErrIllegalResourceVersionFormat
		}
		resourceVersion = &i
	}
	ownerUID, err := optionalUIDFromAPI(resource.Metadata.OwnerUid)
	if err != nil {
		return nil, err
	}
	return &Catalog{
		Resource: Resource{
			Name:            *resource.Metadata.Name,
			Labels:          lo.FromPtrOr(resource.Metadata.Labels, make(map[string]string)),
			Annotations:     lo.FromPtr(resource.Metadata.Annotations),
			Generation:      clonePtr(resource.Metadata.Generation),
			Owner:           clonePtr(resource.Metadata.Owner),
			OwnerUID:        ownerUID,
			ResourceVersion: resourceVersion,
		},
		Spec:   MakeJSONField(resource.Spec),
		Status: MakeJSONField(status),
	}, nil
}

func CatalogAPIVersion() string {
	return fmt.Sprintf("%s/%s", domain.APIGroup, domain.CatalogAPIVersion)
}

func (c *Catalog) ToApiResource(opts ...APIResourceOption) (*domain.Catalog, error) {
	if c == nil {
		return &domain.Catalog{}, nil
	}

	var spec domain.CatalogSpec
	if c.Spec != nil {
		spec = c.Spec.Data
	}

	status := domain.CatalogStatus{Conditions: []domain.Condition{}}
	if c.Status != nil {
		status = c.Status.Data
	}

	return &domain.Catalog{
		ApiVersion: CatalogAPIVersion(),
		Kind:       domain.CatalogKind,
		Metadata: domain.ObjectMeta{
			Name:              lo.ToPtr(c.Name),
			Uid:               UIDToAPI(c.UID),
			CreationTimestamp: lo.ToPtr(c.CreatedAt.UTC()),
			Labels:            lo.ToPtr(util.EnsureMap(c.Resource.Labels)),
			Annotations:       lo.ToPtr(util.EnsureMap(c.Resource.Annotations)),
			Generation:        clonePtr(c.Generation),
			Owner:             clonePtr(c.Owner),
			OwnerUid:          UIDToAPI(lo.FromPtr(c.OwnerUID)),
			ResourceVersion:   lo.Ternary(c.ResourceVersion != nil, lo.ToPtr(strconv.FormatInt(lo.FromPtr(c.ResourceVersion), 10)), nil),
		},
		Spec:   spec,
		Status: &status,
	}, nil
}

func CatalogsToApiResource(catalogs []Catalog, cont *string, numRemaining *int64) (domain.CatalogList, error) {
	catalogList := make([]domain.Catalog, len(catalogs))
	for i, catalog := range catalogs {
		apiResource, _ := catalog.ToApiResource()
		catalogList[i] = *apiResource
	}
	ret := domain.CatalogList{
		ApiVersion: CatalogAPIVersion(),
		Kind:       domain.CatalogListKind,
		Items:      catalogList,
		Metadata:   domain.ListMeta{},
	}
	if cont != nil {
		ret.Metadata.Continue = cont
		ret.Metadata.RemainingItemCount = numRemaining
	}
	return ret, nil
}

func (c *Catalog) GetKind() string {
	return domain.CatalogKind
}

func (c *Catalog) HasNilSpec() bool {
	return c.Spec == nil
}

func (c *Catalog) HasSameSpecAs(otherResource any) bool {
	other, ok := otherResource.(*Catalog)
	if !ok {
		return false
	}
	if other == nil {
		return false
	}
	if c.Spec == nil && other.Spec == nil {
		return true
	}
	if (c.Spec == nil && other.Spec != nil) || (c.Spec != nil && other.Spec == nil) {
		return false
	}
	return reflect.DeepEqual(c.Spec.Data, other.Spec.Data)
}

func (c *Catalog) GetStatusAsJson() ([]byte, error) {
	if c.Status == nil {
		return []byte("null"), nil
	}
	return c.Status.MarshalJSON()
}

// CatalogItem represents a cached catalog item in the database.
type CatalogItem struct {
	UID          uuid.UUID                          `gorm:"column:uid;type:uuid;primaryKey;default:gen_random_uuid()" selector:"metadata.uid"`
	OrgID        uuid.UUID                          `gorm:"type:uuid;not null;uniqueIndex:,composite:org_catalog_name_uq,priority:1"`
	Organization Organization                       `gorm:"foreignKey:OrgID"`
	CatalogName  string                             `gorm:"not null;uniqueIndex:,composite:org_catalog_name_uq,priority:2" selector:"metadata.catalog"`
	CatalogUID   *uuid.UUID                         `gorm:"type:uuid" selector:"metadata.catalogUid"`
	AppName      string                             `gorm:"not null;uniqueIndex:,composite:org_catalog_name_uq,priority:3" selector:"metadata.name"`
	Owner        *string                            `gorm:"index" selector:"metadata.owner"`
	OwnerUID     *uuid.UUID                         `gorm:"type:uuid" selector:"metadata.ownerUid"`
	Spec         *JSONField[domain.CatalogItemSpec] `gorm:"type:jsonb"`
	Labels       JSONMap[string, string]            `gorm:"type:jsonb" selector:"metadata.labels,hidden,private"`
	Annotations  JSONMap[string, string]            `gorm:"type:jsonb"`
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

// ResolveSelector implements selector.SelectorResolver for catalog item fields.
func (ci *CatalogItem) ResolveSelector(name selector.SelectorName) (*selector.SelectorField, error) {
	switch name.String() {
	case "fleet":
		return ci.fleetSelector(selector.String, "f.name", 253), nil
	case "fleetUid":
		return ci.fleetSelector(selector.UUID, "f.uid", 36), nil
	case "spec.category":
		return &selector.SelectorField{
			Type:      selector.String,
			FieldName: "spec->>'category'",
			FieldType: "jsonb",
		}, nil
	case "spec.type":
		return &selector.SelectorField{
			Type:      selector.String,
			FieldName: "spec->>'type'",
			FieldType: "jsonb",
		}, nil
	default:
		return nil, nil
	}
}

// fleetSelector selects the items that the fleets with the given values in column use.
func (ci *CatalogItem) fleetSelector(valueType selector.SelectorType, column string, maxValueLength int) *selector.SelectorField {
	return &selector.SelectorField{
		Type:      valueType,
		FieldName: "(catalog_items.catalog_name, catalog_items.app_name)",
		Subquery: &selector.SubquerySelector{
			Template: `(catalog_items.catalog_name, catalog_items.app_name) IN (
	SELECT DISTINCT r.ref->>'catalog', r.ref->>'item'
	FROM fleets f
	CROSS JOIN LATERAL (
		SELECT f.spec->'template'->'spec'->'os'->'catalogItemRef'
		UNION ALL SELECT jsonb_path_query(f.spec, '$.template.spec.applications[*].catalogItemRef')
		UNION ALL SELECT jsonb_path_query(f.spec, '$.template.spec.applications[*].volumes[*].image.catalogItemRef')
	) r(ref)
	WHERE f.org_id = {org_id}
		AND f.deleted_at IS NULL
		AND ` + column + ` IN ({values})
		AND r.ref IS NOT NULL
)`,
			Args:           map[string]any{"org_id": ci.OrgID},
			MaxValues:      100,
			MaxValueLength: maxValueLength,
		},
	}
}

// ListSelectors implements selector.SelectorResolver.
func (ci *CatalogItem) ListSelectors() selector.SelectorNameSet {
	return selector.NewSelectorFieldNameSet().Add(
		selector.NewSelectorName("fleet"),
		selector.NewSelectorName("fleetUid"),
		selector.NewSelectorName("spec.category"),
		selector.NewSelectorName("spec.type"),
	)
}

func (ci *CatalogItem) BeforeCreate(_ *gorm.DB) error {
	if ci.UID == uuid.Nil {
		ci.UID = uuid.New()
	}
	return nil
}

func (ci *CatalogItem) String() string {
	val, _ := json.Marshal(ci)
	return string(val)
}

func CatalogItemAPIVersion() string {
	return fmt.Sprintf("%s/%s", domain.APIGroup, domain.CatalogAPIVersion)
}

func (ci *CatalogItem) ToApiResource() *domain.CatalogItem {
	if ci == nil {
		return &domain.CatalogItem{}
	}

	var spec domain.CatalogItemSpec
	if ci.Spec != nil {
		spec = ci.Spec.Data
	}

	return &domain.CatalogItem{
		ApiVersion: CatalogItemAPIVersion(),
		Kind:       domain.CatalogItemKind,
		Metadata: domain.CatalogItemMeta{
			Name:              lo.ToPtr(ci.AppName),
			Uid:               UIDToAPI(ci.UID),
			Catalog:           ci.CatalogName,
			CatalogUid:        UIDToAPI(lo.FromPtr(ci.CatalogUID)),
			Owner:             clonePtr(ci.Owner),
			OwnerUid:          UIDToAPI(lo.FromPtr(ci.OwnerUID)),
			CreationTimestamp: lo.ToPtr(ci.CreatedAt.UTC()),
			Labels:            lo.ToPtr(util.EnsureMap(ci.Labels)),
			Annotations:       lo.ToPtr(util.EnsureMap(ci.Annotations)),
		},
		Spec: spec,
	}
}

func CatalogItemsToApiResource(items []CatalogItem, cont *string, numRemaining *int64) domain.CatalogItemList {
	itemList := make([]domain.CatalogItem, len(items))
	for i, item := range items {
		itemList[i] = *item.ToApiResource()
	}
	ret := domain.CatalogItemList{
		ApiVersion: CatalogItemAPIVersion(),
		Kind:       domain.CatalogItemListKind,
		Items:      itemList,
		Metadata:   domain.ListMeta{},
	}
	if cont != nil {
		ret.Metadata.Continue = cont
		ret.Metadata.RemainingItemCount = numRemaining
	}
	return ret
}

func NewCatalogItemFromApiResource(orgId uuid.UUID, catalogName string, resource *domain.CatalogItem) (*CatalogItem, error) {
	if resource == nil || resource.Metadata.Name == nil {
		return &CatalogItem{}, nil
	}

	ownerUID, err := optionalUIDFromAPI(resource.Metadata.OwnerUid)
	if err != nil {
		return nil, err
	}
	return &CatalogItem{
		OrgID:       orgId,
		CatalogName: catalogName,
		AppName:     *resource.Metadata.Name,
		Owner:       clonePtr(resource.Metadata.Owner),
		OwnerUID:    ownerUID,
		Spec:        MakeJSONField(resource.Spec),
		Labels:      lo.FromPtrOr(resource.Metadata.Labels, make(map[string]string)),
		Annotations: lo.FromPtr(resource.Metadata.Annotations),
	}, nil
}
