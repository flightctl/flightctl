package spec

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/agent/client"
	"github.com/flightctl/flightctl/internal/agent/device/errors"
	agentclient "github.com/flightctl/flightctl/internal/api/client/agent"
	convertv1beta1 "github.com/flightctl/flightctl/internal/api/convert/v1beta1"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/firmwarepolicy"
	"github.com/flightctl/flightctl/pkg/log"
	"github.com/flightctl/flightctl/pkg/poll"
	"github.com/flightctl/flightctl/pkg/ring_buffer"
)

const (
	longPollTimeout = 4 * time.Minute
	// minPollDelay paces successful / no-content polls so a fast response
	// does not immediately hammer /rendered.
	minPollDelay = 5 * time.Second

	errorBaseDelay     = 5 * time.Second
	errorBackoffFactor = 2.0
	maxErrorPollDelay  = 5 * time.Minute
	errorJitterFactor  = 0.2
)

// watcher wraps a ring buffer to implement the Watcher interface
type watcher struct {
	buffer *ring_buffer.RingBuffer[*v1beta1.Device]
}

func newWatcher() *watcher {
	return &watcher{
		buffer: ring_buffer.NewRingBuffer[*v1beta1.Device](3),
	}
}

func (w *watcher) Pop() (*v1beta1.Device, error) {
	return w.buffer.Pop()
}

func (w *watcher) TryPop() (*v1beta1.Device, bool, error) {
	return w.buffer.TryPop()
}

// privateWatcher carries the private device model to firmware-aware consumers.
type privateWatcher struct {
	buffer *ring_buffer.RingBuffer[*domain.Device]
}

func newPrivateWatcher() *privateWatcher {
	return &privateWatcher{
		buffer: ring_buffer.NewRingBuffer[*domain.Device](3),
	}
}

func (w *privateWatcher) Pop() (*domain.Device, error) {
	return w.buffer.Pop()
}

func (w *privateWatcher) TryPop() (*domain.Device, bool, error) {
	return w.buffer.TryPop()
}

// LastStatusInvalidator is called when the server returns ConflictPaused so the next status sync pushes device details.
// Implemented by status.Manager.
type LastStatusInvalidator interface {
	InvalidateLastStatus()
}

type FirmwarePolicyReceiver interface {
	PolicyRequired() bool
	RequirePolicy()
}

type Publisher interface {
	Run(ctx context.Context)
	Watch() Watcher
	WatchPrivate() PrivateWatcher
	WatchConsoles() Watcher
	WatchLogSessions() Watcher
	SetClient(client.Management)
	SetFirmwareEnabled(bool)
	SetOnConflictPausedInvalidator(LastStatusInvalidator)
	SetFirmwarePolicyReceiver(FirmwarePolicyReceiver)
	ResetVersion(version string)
}

type publisher struct {
	managementClient            client.Management
	deviceName                  string
	watchers                    []*watcher
	privateWatchers             []*privateWatcher
	consoleWatchers             []*watcher
	logSessionWatchers          []*watcher
	lastKnownVersion            string
	stopped                     atomic.Bool
	log                         *log.PrefixLogger
	pollConfig                  poll.Config
	errorBackoff                poll.Config
	deviceNotFoundHandler       func() error
	onConflictPausedInvalidator LastStatusInvalidator
	firmwarePolicy              FirmwarePolicyReceiver
	firmwareEnabled             atomic.Bool
	mu                          sync.Mutex
}

func defaultErrorBackoff() poll.Config {
	return poll.Config{
		BaseDelay:    errorBaseDelay,
		Factor:       errorBackoffFactor,
		MaxDelay:     maxErrorPollDelay,
		JitterFactor: errorJitterFactor,
	}
}

func newPublisher(deviceName string,
	pollConfig poll.Config,
	errorBackoff poll.Config,
	lastKnownVersion string,
	deviceNotFoundHandler func() error,
	log *log.PrefixLogger) Publisher {
	return &publisher{
		deviceName:            deviceName,
		pollConfig:            pollConfig,
		errorBackoff:          errorBackoff,
		lastKnownVersion:      lastKnownVersion,
		deviceNotFoundHandler: deviceNotFoundHandler,
		log:                   log,
	}
}

func (n *publisher) ResetVersion(version string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.lastKnownVersion = version
}

func (n *publisher) getRenderedFromManagementAPIWithRetry(
	ctx context.Context,
	renderedVersion string,
) (*v1beta1.Device, *domain.Device, bool, error) {
	params := &v1beta1.GetRenderedDeviceParams{}
	if renderedVersion != "" {
		params.KnownRenderedVersion = &renderedVersion
	}
	checkPolicy := n.firmwarePolicy != nil && !n.firmwarePolicy.PolicyRequired()
	var editors []agentclient.RequestEditorFn
	if checkPolicy {
		editors = append(editors, func(_ context.Context, req *http.Request) error {
			req.Header.Set(firmwarepolicy.CheckPolicyHeader, "true")
			return nil
		})
	}

	if n.firmwareEnabled.Load() {
		privateClient, ok := n.managementClient.(client.FirmwareManagement)
		if !ok {
			return nil, nil, false, fmt.Errorf("%w: private firmware rendered transport is unavailable", errors.ErrGettingDeviceSpec)
		}
		device, statusCode, policyRequired, err := privateClient.GetRenderedDevicePrivate(ctx, n.deviceName, params, editors...)
		if err != nil {
			n.log.Debugf("Failed to get private rendered device spec: %v", err)
			return nil, nil, false, fmt.Errorf("%w: %w", errors.ErrGettingDeviceSpec, err)
		}
		if checkPolicy && policyRequired {
			n.firmwarePolicy.RequirePolicy()
		}
		switch statusCode {
		case http.StatusOK:
			if device == nil {
				return nil, nil, false, errors.ErrNilResponse
			}
			return convertv1beta1.NewDeviceConverter().FromDomain(device), device, true, nil
		case http.StatusAccepted:
			if device == nil {
				return nil, nil, false, errors.ErrNilResponse
			}
			public := convertv1beta1.NewDeviceConverter().FromDomain(device)
			if !isConsoleOnlyResponse(public) {
				return nil, nil, false, fmt.Errorf("%w: accepted response was not a console-only update", errors.ErrGettingDeviceSpec)
			}
			return public, device, true, nil
		case http.StatusNoContent, http.StatusConflict:
			return nil, nil, true, errors.ErrNoContent
		default:
			return nil, nil, false, fmt.Errorf("%w: unexpected status code %d", errors.ErrGettingDeviceSpec, statusCode)
		}
	}

	resp, statusCode, policyRequired, err := n.managementClient.GetRenderedDevice(ctx, n.deviceName, params, editors...)
	if err != nil {
		n.log.Debugf("Failed to get rendered device spec: %v", err)
		return nil, nil, false, fmt.Errorf("%w: %w", errors.ErrGettingDeviceSpec, err)
	}
	if checkPolicy && policyRequired {
		n.firmwarePolicy.RequirePolicy()
	}

	switch statusCode {
	case http.StatusOK:
		if resp == nil {
			// 200 OK but response is nil
			return nil, nil, false, errors.ErrNilResponse
		}
		return resp, nil, true, nil

	case http.StatusAccepted:
		if resp == nil {
			return nil, nil, false, errors.ErrNilResponse
		}
		if !isConsoleOnlyResponse(resp) {
			return nil, nil, false, fmt.Errorf("%w: accepted response was not a console-only update", errors.ErrGettingDeviceSpec)
		}
		return resp, nil, true, nil

	case http.StatusNoContent, http.StatusConflict:
		// no new content available, spec unchanged
		return nil, nil, true, errors.ErrNoContent

	default:
		// unexpected status codes
		return nil, nil, false, fmt.Errorf("%w: unexpected status code %d", errors.ErrGettingDeviceSpec, statusCode)
	}
}

func (n *publisher) Watch() Watcher {
	n.mu.Lock()
	defer n.mu.Unlock()
	w := newWatcher()
	n.watchers = append(n.watchers, w)
	if n.stopped.Load() {
		w.buffer.Stop()
	}
	return w
}

func (n *publisher) WatchPrivate() PrivateWatcher {
	n.mu.Lock()
	defer n.mu.Unlock()
	w := newPrivateWatcher()
	n.privateWatchers = append(n.privateWatchers, w)
	if n.stopped.Load() {
		w.buffer.Stop()
	}
	return w
}

func (n *publisher) WatchConsoles() Watcher {
	n.mu.Lock()
	defer n.mu.Unlock()
	w := newWatcher()
	n.consoleWatchers = append(n.consoleWatchers, w)
	if n.stopped.Load() {
		w.buffer.Stop()
	}
	return w
}

func (n *publisher) WatchLogSessions() Watcher {
	n.mu.Lock()
	defer n.mu.Unlock()
	w := newWatcher()
	n.logSessionWatchers = append(n.logSessionWatchers, w)
	if n.stopped.Load() {
		w.buffer.Stop()
	}
	return w
}

func isConsoleOnlyResponse(device *v1beta1.Device) bool {
	if device == nil || device.Metadata.Annotations == nil {
		return false
	}
	return (*device.Metadata.Annotations)[v1beta1.DeviceAnnotationRenderedConsoleOnly] == "true"
}

func isLogSessionOnlyResponse(device *v1beta1.Device) bool {
	if device == nil || device.Metadata.Annotations == nil {
		return false
	}
	return (*device.Metadata.Annotations)[v1beta1.DeviceAnnotationRenderedLogsOnly] == "true"
}

func (n *publisher) SetClient(client client.Management) {
	n.managementClient = client
}

func (n *publisher) SetFirmwareEnabled(enabled bool) {
	n.firmwareEnabled.Store(enabled)
}

func (n *publisher) SetFirmwarePolicyReceiver(receiver FirmwarePolicyReceiver) {
	n.firmwarePolicy = receiver
}

func (n *publisher) SetFirmwareEnabled(enabled bool) {
	n.firmwareEnabled.Store(enabled)
}

func (n *publisher) SetOnConflictPausedInvalidator(invalidator LastStatusInvalidator) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.onConflictPausedInvalidator = invalidator
}

// pollAndPublish fetches the rendered spec once. Returns a non-nil error for
// failures that should trigger exponential backoff before the next poll.
// 204/timeout and successful 200 return nil (normal pacing).
func (n *publisher) pollAndPublish(ctx context.Context) error {
	if n.stopped.Load() {
		n.log.Debug("Publisher is stopped, skipping poll")
		return nil
	}

	n.log.Debugf("Polling management service for new rendered device spec: last known version: %s", n.lastKnownVersion)

	var newDesired *v1beta1.Device
	var privateDesired *domain.Device

	var cancel context.CancelFunc
	startTime := time.Now()
	ctx, cancel = context.WithTimeout(ctx, longPollTimeout)
	defer cancel()
	err := poll.BackoffWithContext(ctx, n.pollConfig, func(ctx context.Context) (bool, error) {
		var retry bool
		var err error
		newDesired, privateDesired, retry, err = n.getRenderedFromManagementAPIWithRetry(ctx, n.lastKnownVersion)
		return retry, err
	})

	duration := time.Since(startTime)
	if duration >= longPollTimeout {
		n.log.Debugf("Dialing management API took: %v", duration)
	}
	if err != nil {
		if errors.Is(err, client.ErrDeviceNotFound) {
			n.log.Warn("Device not found on management server")
			if n.deviceNotFoundHandler == nil {
				return err
			}
			if handlerErr := n.deviceNotFoundHandler(); handlerErr != nil {
				n.log.Warnf("Failed to handle device not found: %v", handlerErr)
				return handlerErr
			}
			n.log.Info("Successfully handled device not found - certificate wiped and agent restarted")
			return nil
		}

		if errors.Is(err, errors.ErrNoContent) || errors.IsTimeoutError(err) {
			n.log.Debug("No new template version from management service")
			return nil
		}
		n.log.Errorf("Received non-retryable error from management service: %v", err)
		return err
	}
	if isConsoleOnlyResponse(newDesired) {
		n.mu.Lock()
		defer n.mu.Unlock()
		for _, w := range n.consoleWatchers {
			if err := w.buffer.Push(newDesired); err != nil {
				n.log.Errorf("Failed to notify console watcher: %v", err)
			}
		}
		return nil
	}

	if isLogSessionOnlyResponse(newDesired) {
		n.mu.Lock()
		defer n.mu.Unlock()
		for _, w := range n.logSessionWatchers {
			if err := w.buffer.Push(newDesired); err != nil {
				n.log.Errorf("Failed to notify log session watcher: %v", err)
			}
		}
		return nil
	}

	n.mu.Lock()
	defer n.mu.Unlock()

	if newDesired.Metadata.Annotations != nil {
		if v, ok := (*newDesired.Metadata.Annotations)[v1beta1.DeviceAnnotationConflictPaused]; ok && v == "true" && n.onConflictPausedInvalidator != nil {
			n.onConflictPausedInvalidator.InvalidateLastStatus()
		}
	}

	newVersion := newDesired.Version()
	n.log.Debugf("Received rendered device with version: '%s'", newVersion)

	newVersionInt := int64(0)
	if newVersion != "" {
		if parsed, err := strconv.ParseInt(newVersion, 10, 64); err == nil {
			newVersionInt = parsed
		}
	}

	lastVersionInt := int64(0)
	if n.lastKnownVersion != "" {
		if parsed, err := strconv.ParseInt(n.lastKnownVersion, 10, 64); err == nil {
			lastVersionInt = parsed
		}
	}

	if newVersionInt > lastVersionInt {
		n.log.Infof("New spec version received: %s -> %s", n.lastKnownVersion, newVersion)
		n.lastKnownVersion = newVersion
	} else {
		n.log.Debugf("Received rendered device with unchanged version %s (last known: %s)", newVersion, n.lastKnownVersion)
	}

	if n.firmwareEnabled.Load() {
		privateDesired := deviceToPrivate(newDesired)
		for _, w := range n.privateWatchers {
			if err := w.buffer.Push(privateDesired); err != nil {
				n.log.Errorf("Failed to notify private watcher: %v", err)
			}
		}
	}
	for _, w := range n.watchers {
		if err := w.buffer.Push(newDesired); err != nil {
			n.log.Errorf("Failed to notify watcher: %v", err)
		}
	}
	return nil
}

// deviceToPrivate converts a public rendered device to the private model via
// JSON without referencing public firmware symbols.
func deviceToPrivate(device *v1beta1.Device) *domain.Device {
	if device == nil {
		return nil
	}
	raw, err := json.Marshal(device)
	if err != nil {
		return nil
	}
	var out domain.Device
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil
	}
	return &out
}

func (n *publisher) Run(ctx context.Context) {
	defer n.stop()
	n.log.Debug("Starting publisher with continuous long-polling")

	errorTries := 0
	backoffCfg := n.errorBackoff

	for {
		if ctx.Err() != nil {
			n.log.Debug("Publisher context done")
			return
		}

		startTime := time.Now()
		err := n.pollAndPublish(ctx)
		elapsed := time.Since(startTime)

		var delay time.Duration
		if err != nil {
			errorTries++
			delay = poll.CalculateBackoffDelay(&backoffCfg, errorTries)
			n.log.Debugf("Poll failed, backing off %v before next poll (attempt %d)", delay, errorTries)
		} else {
			errorTries = 0
			if elapsed < minPollDelay {
				delay = minPollDelay - elapsed
				n.log.Debugf("Poll completed quickly, waiting %v before next poll", delay)
			}
		}
		if delay <= 0 {
			continue
		}

		select {
		case <-ctx.Done():
			n.log.Debug("Publisher context done during delay")
			return
		case <-time.After(delay):
		}
	}
}

func (n *publisher) stop() {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.stopped.Store(true)
	for _, w := range n.watchers {
		w.buffer.Stop()
	}
	for _, w := range n.privateWatchers {
		w.buffer.Stop()
	}
	for _, w := range n.consoleWatchers {
		w.buffer.Stop()
	}
	for _, w := range n.logSessionWatchers {
		w.buffer.Stop()
	}
}
