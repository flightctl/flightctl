"""Deliberate offline-device probe for GET /devices/{name}/logs.

The generated run asks this operation about a device that is never created,
so it exercises request validation and the 404 path at the ordinary deadline
(see the hook in core/v1beta1/hooks.py). The documented 503 for a device that
exists with no agent behind it cannot be reached that way: the service waits
for a link for the whole acceptance budget, which outlasts the generated
tests' deadline. This probe covers that one outcome, once, on a device it
creates and removes itself.
"""
import os
import uuid

import pytest
import requests

from conftest import resilient_session

# The suite identity run_suite.sh exports alongside API_VERSION. Device logs
# are served by core/v1beta1 only, and "v1beta1" alone would not distinguish
# it from the imagebuilder suite, so the probe keys on the full identity.
# Where it does apply it always runs: if the operation were missing the
# request would answer 404 and this would fail, which is the intended report.
API_SUITE = os.environ.get("API_SUITE", "")
CORE_V1BETA1 = "core/v1beta1"

pytestmark = pytest.mark.skipif(
    API_SUITE != CORE_V1BETA1,
    reason=f"device logs are served by {CORE_V1BETA1}; this suite is {API_SUITE or 'unset'}",
)

API_VERSION = os.environ.get("API_VERSION", "")
BASE_URL = os.environ.get("BASE_URL", "")
TOKEN = os.environ.get("SCHEMATHESIS_TOKEN", "")

DEVICES_PATH = "/devices"
API_GROUP = "flightctl.io"

# The service waits out its acceptance budget looking for a link that will
# never appear before it answers. This bound belongs to this one deliberately
# offline request: it is not a general client timeout, and nothing else in the
# suite reads it.
OFFLINE_DEVICE_TIMEOUT_SECONDS = 90
FIXTURE_TIMEOUT_SECONDS = 30

EXPECTED_STATUS = 503
EXPECTED_REASON = "DeviceUnreachable"

# The log read is made on a plain session, deliberately: the shared session
# retries, and a retry here could answer a genuine refusal with a second
# attempt and hide it. The retrying session is used only to create and remove
# the fixture device, where a transient connection error is noise rather than
# the thing under test.
_single_attempt = requests.Session()


def _headers():
    headers = {}
    if API_VERSION:
        headers["Flightctl-API-Version"] = API_VERSION
    if TOKEN:
        headers["Authorization"] = f"Bearer {TOKEN}"
    return headers


@pytest.fixture
def offline_device():
    """A device this test creates, that no agent will ever enrol against.

    Teardown asserts on the delete, so a cleanup that silently failed is
    reported as an error on this test rather than left to leak. It is raised
    separately from any failure in the test body, so neither hides the other.
    """
    name = f"st-offline-logs-{uuid.uuid4().hex[:12]}"
    created = resilient_session.post(
        f"{BASE_URL}{DEVICES_PATH}",
        json={
            "apiVersion": f"{API_GROUP}/{API_VERSION}",
            "kind": "Device",
            "metadata": {"name": name},
        },
        headers=_headers(),
        verify=False,
        timeout=FIXTURE_TIMEOUT_SECONDS,
    )
    # A conflict means the name is already taken by something this test did
    # not create, so it must not be removed on the way out.
    assert created.status_code != 409, f"device {name} already exists; not creating or removing it"
    assert created.status_code in (200, 201), (
        f"could not create the probe device {name}: HTTP {created.status_code}"
    )

    try:
        yield name
    finally:
        deleted = resilient_session.delete(
            f"{BASE_URL}{DEVICES_PATH}/{name}",
            headers=_headers(),
            verify=False,
            timeout=FIXTURE_TIMEOUT_SECONDS,
        )
        # 200 is the documented success. 404 is accepted only because it means
        # the device is already gone, which is the state this teardown exists
        # to reach; both are declared responses for this operation.
        assert deleted.status_code in (200, 404), (
            f"could not remove the probe device {name}: HTTP {deleted.status_code}"
        )


def test_logs_from_a_device_with_no_agent_report_device_unreachable(offline_device):
    """A device that exists with no link answers 503 DeviceUnreachable."""
    response = _single_attempt.get(
        f"{BASE_URL}{DEVICES_PATH}/{offline_device}/logs",
        params={"source": "journal"},
        headers=_headers(),
        verify=False,
        timeout=OFFLINE_DEVICE_TIMEOUT_SECONDS,
    )

    # Anything other than the documented refusal is a failure, including every
    # other 5xx: this asserts one specific outcome, it does not tolerate
    # server errors.
    assert response.status_code == EXPECTED_STATUS, (
        f"expected HTTP {EXPECTED_STATUS} for a device with no agent, "
        f"got {response.status_code}"
    )

    body = response.json()
    assert body.get("kind") == "Status", f"expected a Status body, got kind {body.get('kind')!r}"
    assert body.get("reason") == EXPECTED_REASON, (
        f"expected reason {EXPECTED_REASON}, got {body.get('reason')!r}"
    )
    assert body.get("code") == EXPECTED_STATUS, (
        f"Status body code {body.get('code')!r} disagrees with the HTTP status"
    )
