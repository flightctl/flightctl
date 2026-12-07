"""Schemathesis hooks entry point for core/v1beta1."""
import uuid

import schemathesis

import core.hooks  # noqa: F401
from common.hooks import register_version

register_version("v1beta1")

# ---------------------------------------------------------------------------
# GET /devices/{name}/logs — always ask about a device that does not exist
# ---------------------------------------------------------------------------
# Left to itself the generated run asks this operation about the devices the
# run has created, and every one of those is an API record with no agent
# behind it. The service answers such a device by waiting for a link to
# appear, for the whole acceptance budget, which is far longer than the
# client's deadline -- so the call is cancelled with no response at all, and
# the run records a request that returned nothing rather than a result it can
# judge.
#
# Pointing the operation at a name that is never created keeps everything
# about it generated: it stays in the examples, fuzzing and stateful phases,
# its query parameters are still generated and still validated, and it keeps
# the ordinary deadline, the schema check and the server-error check. What
# changes is only which device is asked about, so the answer is the documented
# 404 and it arrives at once.
#
# The one outcome this gives up -- the 503 for a device that exists with no
# agent behind it -- is covered explicitly by test_device_logs.py, on a device
# that test creates and removes itself.
DEVICE_LOGS_PATH = "/devices/{name}/logs"

# A fresh name per run, in the same shape as the names the suite generates but
# never handed to a create call, so no run and no parallel worker can bring it
# into existence. It is fixed for the life of the process, so every call this
# hook rewrites asks about the same absent device.
ABSENT_DEVICE_NAME = f"st-absent-logs-{uuid.uuid4().hex[:12]}"


@schemathesis.hook("before_call").apply_to(method="GET")
def target_absent_device_for_logs(ctx, case, **kwargs):
    """Point generated log reads at a device that was never created.

    The operation is selected here rather than through a path filter on
    apply_to: that filter does not narrow a before_call hook to one path, and
    a hook registered with it still runs for the other GET operations, which
    would redirect them too.
    """
    if ctx.operation.path != DEVICE_LOGS_PATH:
        return
    if case.path_parameters is None:
        case.path_parameters = {}
    case.path_parameters["name"] = ABSENT_DEVICE_NAME
