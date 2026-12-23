package client

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	client "github.com/flightctl/flightctl/internal/api/client/agent"
	"github.com/flightctl/flightctl/internal/domain"
)

var _ Enrollment = (*enrollment)(nil)
var _ FirmwareEnrollment = (*enrollment)(nil)

func NewEnrollment(
	client *client.ClientWithResponses, cb RPCMetricsCallback,
) Enrollment {
	return &enrollment{
		client:                 client,
		rpcMetricsCallbackFunc: cb,
	}
}

type enrollment struct {
	client                 *client.ClientWithResponses
	rpcMetricsCallbackFunc RPCMetricsCallback
}

func (e *enrollment) SetRPCMetricsCallback(cb RPCMetricsCallback) {
	e.rpcMetricsCallbackFunc = cb
}

func (e *enrollment) CreateEnrollmentRequest(ctx context.Context, req v1beta1.EnrollmentRequest, cb ...client.RequestEditorFn) (*v1beta1.EnrollmentRequest, error) {
	start := time.Now()
	resp, err := e.client.CreateEnrollmentRequestWithResponse(ctx, req, cb...)

	if e.rpcMetricsCallbackFunc != nil {
		e.rpcMetricsCallbackFunc("create_enrollmentrequest_duration", time.Since(start).Seconds(), err)
	}

	if err != nil {
		return nil, err
	}
	if resp.HTTPResponse != nil {
		defer func() { _ = resp.HTTPResponse.Body.Close() }()
	}

	switch resp.StatusCode() {
	case http.StatusCreated:
		if resp.JSON201 != nil {
			return resp.JSON201, nil
		}
	case http.StatusConflict:
		// An enrollment request already exists, so get and return it
		return e.GetEnrollmentRequest(ctx, *req.Metadata.Name)
	}
	return nil, fmt.Errorf("create enrollmentrequest failed: %s", responseStatus(resp.Status(), resp.Body))
}

// responseStatus describes a non-success API response without discarding the
// server-provided message, which is the only clue for enrollment rejections.
func responseStatus(status string, body []byte) string {
	message := strings.TrimSpace(string(body))
	var apiStatus v1beta1.Status
	if err := json.Unmarshal(body, &apiStatus); err == nil && apiStatus.Message != "" {
		message = apiStatus.Message
	}
	if message == "" {
		message = ErrEmptyResponse.Error()
	}
	return fmt.Sprintf("%s: %s", status, message)
}

func (e *enrollment) GetEnrollmentRequest(ctx context.Context, id string, cb ...client.RequestEditorFn) (*v1beta1.EnrollmentRequest, error) {
	start := time.Now()
	resp, err := e.client.GetEnrollmentRequestWithResponse(ctx, id, cb...)

	if e.rpcMetricsCallbackFunc != nil {
		e.rpcMetricsCallbackFunc("get_enrollmentrequest_duration", time.Since(start).Seconds(), err)
	}

	if err != nil {
		return nil, err
	}
	if resp.HTTPResponse != nil {
		defer func() { _ = resp.HTTPResponse.Body.Close() }()
	}

	if resp.StatusCode() != http.StatusOK || resp.JSON200 == nil {
		return nil, fmt.Errorf("get enrollmentrequest failed: %s", responseStatus(resp.Status(), resp.Body))
	}

	return resp.JSON200, nil
}

// CreateEnrollmentRequestPrivate sends the private enrollment graph so
// firmware status can be carried without changing the public Enrollment
// interface.
func (e *enrollment) CreateEnrollmentRequestPrivate(ctx context.Context, req domain.EnrollmentRequest, cb ...client.RequestEditorFn) (*domain.EnrollmentRequest, error) {
	start := time.Now()
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	resp, err := privateRequest(ctx, e.client, http.MethodPost, "/internal/enrollmentrequests", bytes.NewReader(body), nil, cb...)
	if e.rpcMetricsCallbackFunc != nil {
		e.rpcMetricsCallbackFunc("create_enrollmentrequest_duration", time.Since(start).Seconds(), err)
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	switch resp.StatusCode {
	case http.StatusCreated:
		var created domain.EnrollmentRequest
		if err := json.Unmarshal(respBody, &created); err != nil {
			return nil, err
		}
		return &created, nil
	case http.StatusConflict:
		if req.Metadata.Name == nil {
			return nil, ErrEmptyResponse
		}
		return e.GetEnrollmentRequestPrivate(ctx, *req.Metadata.Name)
	}
	return nil, fmt.Errorf("create enrollmentrequest failed: %s", responseStatus(resp.Status, respBody))
}

func (e *enrollment) GetEnrollmentRequestPrivate(ctx context.Context, id string, cb ...client.RequestEditorFn) (*domain.EnrollmentRequest, error) {
	start := time.Now()
	resp, err := privateRequest(ctx, e.client, http.MethodGet, fmt.Sprintf("/internal/enrollmentrequests/%s", url.PathEscape(id)), nil, nil, cb...)
	if e.rpcMetricsCallbackFunc != nil {
		e.rpcMetricsCallbackFunc("get_enrollmentrequest_duration", time.Since(start).Seconds(), err)
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("get enrollmentrequest failed: %s", responseStatus(resp.Status, respBody))
	}
	var request domain.EnrollmentRequest
	if err := json.Unmarshal(respBody, &request); err != nil {
		return nil, err
	}
	return &request, nil
}
