package domain

import "time"

type ParentConnectionState string

const (
	ParentConnectionStateNotConfigured ParentConnectionState = "NotConfigured"
	ParentConnectionStatePending       ParentConnectionState = "Pending"
	ParentConnectionStateConnected     ParentConnectionState = "Connected"
	ParentConnectionStateDisconnected  ParentConnectionState = "Disconnected"
	ParentConnectionStateRejected      ParentConnectionState = "Rejected"
)

type ParentConnectionOrganization struct {
	ID          string `json:"id"`
	DisplayName string `json:"displayName"`
	Status      string `json:"status"`
}

type ParentConnectionRefusedItem struct {
	Kind         string     `json:"kind"`
	Name         string     `json:"name"`
	Organization string     `json:"organization"`
	InstanceID   string     `json:"instanceId,omitempty"`
	Reason       string     `json:"reason"`
	NextTryTime  *time.Time `json:"nextTryTime,omitempty"`
}

type ParentConnectionError struct {
	Time    time.Time `json:"time"`
	Reason  string    `json:"reason"`
	Message string    `json:"message"`
}

type ParentConnection struct {
	State                     ParentConnectionState          `json:"state"`
	InstanceID                string                         `json:"instanceId,omitempty"`
	DisplayName               string                         `json:"displayName,omitempty"`
	ParentURL                 string                         `json:"parentUrl,omitempty"`
	LastReportTime            *time.Time                     `json:"lastReportTime,omitempty"`
	Organizations             []ParentConnectionOrganization `json:"organizations"`
	CertificateExpirationTime *time.Time                     `json:"certificateExpirationTime,omitempty"`
	LastError                 *ParentConnectionError         `json:"lastError,omitempty"`
	RefusedItemCount          int                            `json:"refusedItemCount"`
	RefusedItems              []ParentConnectionRefusedItem  `json:"refusedItems"`
}
