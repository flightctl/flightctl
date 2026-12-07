"""Unit tests for shared Schemathesis API hooks."""

import json
from copy import deepcopy
from types import SimpleNamespace
from urllib.parse import urlsplit

import pytest
import requests
import schemathesis
from hypothesis import given, settings, strategies as st
from schemathesis.core.transport import Response
from schemathesis.generation import GenerationMode
from schemathesis.generation.stateful.state_machine import StepOutput
from schemathesis.hooks import GLOBAL_HOOK_DISPATCHER, HookContext, dispatch_before_call
from schemathesis.specs.openapi import expressions
from schemathesis.specs.openapi.stateful import collect_transitions, into_step_input
from urllib3._collections import HTTPHeaderDict

from common import hooks
from core import hooks as core_hooks  # noqa: F401 -- registers CatalogItem hooks


@pytest.mark.parametrize("delivery", [True, False, "omitted"])
@pytest.mark.parametrize("repo_type", ["oci", "git", "http"])
def test_repository_delivery_flag_follows_repository_type(delivery, repo_type):
    spec = {"type": repo_type, "registry": "quay.io", "url": "https://example.com"}
    if delivery != "omitted":
        spec["devicePullAccess"] = delivery
    body = {"kind": "Repository", "metadata": {"name": "registry"}, "spec": spec}
    original = deepcopy(body)
    context = SimpleNamespace(operation=SimpleNamespace(path="/repositories/{name}", method="PUT"))

    result = hooks.mutate_body(context, body)

    if repo_type == "oci" and delivery != "omitted":
        assert result["spec"]["devicePullAccess"] is delivery
    else:
        assert "devicePullAccess" not in result["spec"]
    assert body == original


@pytest.mark.parametrize(
    ("prefix", "path", "expected_kind"),
    [
        ("/devices", "/devices", "Device"),
        ("/devices", "/devices/{name}", "Device"),
        ("/devices", "/devices/{name}/decommission", None),
        ("/devices", "/devices/{name}/status", "Device"),
        ("/fleets", "/fleets/{name}/status", "Fleet"),
        ("/enrollmentrequests", "/enrollmentrequests/{name}/status", "EnrollmentRequest"),
        ("/catalogs/{catalog}/items", "/catalogs/{catalog}/items/{name}", "CatalogItem"),
        ("/catalogs", "/catalogs/{name}", "Catalog"),
    ],
)
def test_kind_for_path_matches_resource_object_routes(monkeypatch, prefix, path, expected_kind):
    monkeypatch.setattr(hooks, "_PATH_TO_KIND", {prefix: expected_kind or "Resource"})

    assert hooks._kind_for_path(path) == expected_kind


def test_action_subresource_body_is_unchanged(monkeypatch):
    monkeypatch.setattr(hooks, "_PATH_TO_KIND", {"/devices": "Device", "/fleets": "Fleet"})
    body = {"target": "Unenroll"}
    original_body = body.copy()
    context = SimpleNamespace(operation=SimpleNamespace(path="/devices/{name}/decommission", method="PUT"))
    case = SimpleNamespace(body=body, path_parameters={"name": "resource-name"})

    case.body = hooks.mutate_body(context, body)
    hooks.sync_put_name(context, case)

    assert body == original_body
    assert case.body == original_body


def test_status_subresource_syncs_resource_identity(monkeypatch):
    monkeypatch.setattr(hooks, "_PATH_TO_KIND", {"/enrollmentrequests": "EnrollmentRequest"})
    monkeypatch.setattr(hooks, "VERSION", "v1beta1")
    body = {"apiVersion": "", "kind": "", "metadata": {}, "spec": {}, "status": {"conditions": []}}
    context = SimpleNamespace(
        operation=SimpleNamespace(path="/enrollmentrequests/{name}/status", method="PUT")
    )
    case = SimpleNamespace(body=body, path_parameters={"name": "resource-name"})

    case.body = hooks.mutate_body(context, body)
    hooks.sync_put_name(context, case)

    assert case.body["apiVersion"] == "flightctl.io/v1beta1"
    assert case.body["kind"] == "EnrollmentRequest"
    assert case.body["metadata"]["name"] == "resource-name"


@pytest.fixture
def catalog_output():
    response_definition = {"responses": {"201": {"description": "Created"}}}
    resource_body = {"content": {"application/json": {"schema": {
        "type": "object",
        "properties": {
            "apiVersion": {"type": "string"},
            "kind": {"type": "string"},
            "metadata": {"type": "object"},
            "spec": {"type": "object"},
        },
    }}}}
    def name_parameter(name):
        return {"name": name, "in": "path", "required": True, "schema": {"type": "string"}}
    schema = schemathesis.openapi.from_dict({
        "openapi": "3.0.3",
        "info": {"title": "Catalog links", "version": "1"},
        "paths": {
            "/catalogs": {"post": {"responses": {"201": {
                "description": "Created",
                "links": {
                    "ReplaceItem": {
                        "operationId": "replaceCatalogItem",
                        "parameters": {"catalog": "$response.body#/metadata/name", "name": "linked-item"},
                        "requestBody": {field: f"$response.body#/{field}"
                                        for field in ("apiVersion", "kind", "metadata", "spec")},
                    },
                    "GetStatus": {
                        "operationId": "getCatalogStatus",
                        "parameters": {"name": "$response.body#/metadata/name"},
                    },
                },
            }}}},
            "/catalogs/{catalog}/items": {"post": response_definition},
            "/catalogs/{catalog}/items/{name}": {"put": {
                "operationId": "replaceCatalogItem",
                "parameters": [name_parameter("catalog"), name_parameter("name")],
                "requestBody": resource_body,
                "responses": {"200": {"description": "Replaced"}},
            }},
            "/catalogs/{name}/status": {"get": {
                "operationId": "getCatalogStatus",
                "parameters": [name_parameter("name")],
                "responses": {"200": {"description": "Status"}},
            }},
        },
    })
    body = {
        "apiVersion": "flightctl.io/v1alpha1",
        "kind": "Catalog",
        "metadata": {"name": "created-catalog", "resourceVersion": "1"},
        "spec": {
            "displayName": "Catalog",
            "type": "container",
            "artifacts": [{"type": "container", "uri": "invalid"}],
            "versions": [{
                "version": "1.0.0",
                "tag": "legacy-tag",
                "digest": "legacy-digest",
                "config": {"envVars": {"MODE": "test"}, "namespace": "helm-only"},
                "deprecation": {},
            }],
        },
    }
    response = Response(
        status_code=201,
        headers={"content-type": ["application/json"]},
        content=json.dumps(body).encode(),
        request=requests.Request("POST", "http://localhost/catalogs").prepare(),
        elapsed=0,
        verify=True,
    )
    return StepOutput(response=response, case=schema["/catalogs"]["POST"].Case())


def linked_catalog_body(output):
    return expressions.evaluate(
        {field: f"$response.body#/{field}" for field in ("apiVersion", "kind", "metadata", "spec")},
        output,
        evaluate_nested=True,
    )


@pytest.mark.parametrize("version", ["v1alpha1", "v1beta1"])
def test_map_body_preserves_linked_response(monkeypatch, catalog_output, version):
    monkeypatch.setattr(hooks, "VERSION", version)
    operation = catalog_output.case.operation.schema["/catalogs/{catalog}/items"]["POST"]
    original = deepcopy(catalog_output.response.json())

    body = hooks.mutate_body(HookContext(operation=operation), linked_catalog_body(catalog_output))

    assert body["kind"] == "CatalogItem"
    assert body["apiVersion"] == f"flightctl.io/{version}"
    assert "resourceVersion" not in body["metadata"]
    assert body["spec"]["type"] == "container"
    assert body["spec"]["artifacts"][0]["uri"] == "quay.io/schemathesis/test"
    version_body = body["spec"]["versions"][0]
    assert version_body["references"] == {"container": "v1.0.0"}
    assert version_body["channels"] == ["stable"]
    assert "tag" not in version_body
    assert "digest" not in version_body
    assert version_body["config"] == {"envVars": {"MODE": "test"}}
    assert version_body["deprecation"]["message"] == "Deprecated by schemathesis test"
    assert catalog_output.response.json() == original


@pytest.mark.parametrize("version", ["v1alpha1", "v1beta1"])
def test_stateful_catalog_item_and_status_links_preserve_response(monkeypatch, catalog_output, version):
    monkeypatch.setattr(hooks, "VERSION", version)
    schema = catalog_output.case.operation.schema
    schema.config.base_url = "http://localhost"
    operations = [
        catalog_output.case.operation,
        schema["/catalogs/{catalog}/items/{name}"]["PUT"],
        schema["/catalogs/{name}/status"]["GET"],
    ]
    links = {link.name: link for link in collect_transitions(operations).operations["POST /catalogs"].outgoing}
    original = deepcopy(catalog_output.response.json())
    requested_paths = []

    def send(_session, request, **_kwargs):
        path = urlsplit(request.url).path
        requested_paths.append(path)
        if request.method == "PUT":
            body = json.loads(request.body)
            assert body["metadata"]["name"] == "linked-item"
            assert body["metadata"]["catalog"] == "created-catalog"
        else:
            assert request.method == "GET"
            assert path == "/catalogs/created-catalog/status"
        response = requests.Response()
        response.status_code = 200
        response.request = request
        response._content = b"{}"
        response.headers["Content-Type"] = "application/json"
        response.raw = SimpleNamespace(headers=HTTPHeaderDict(response.headers), version=11)
        return response

    monkeypatch.setattr(requests.Session, "send", send)
    # Always select link values so the regression deterministically exercises both transitions.
    calibration = SimpleNamespace(use_probability=lambda _: 1.0, is_calibrated=lambda _: True)

    @settings(max_examples=1, deadline=None, derandomize=True)
    @given(st.data())
    def follow_links(data):
        for name in ("ReplaceItem", "GetStatus"):
            link = links[name]
            transition = data.draw(into_step_input(
                target=link.target, link=link, modes=[GenerationMode.POSITIVE],
                link_calibration=calibration,
            )(catalog_output))
            assert transition.case.call().status_code == 200
        assert catalog_output.response.json() == original

    follow_links()
    assert requested_paths == [
        "/catalogs/created-catalog/items/linked-item",
        "/catalogs/created-catalog/status",
    ]


@pytest.mark.parametrize("version", ["v1alpha1", "v1beta1"])
@pytest.mark.parametrize("method", ["POST", "PUT"])
def test_before_call_preserves_linked_catalog_response_identity(monkeypatch, catalog_output, version, method):
    monkeypatch.setattr(hooks, "VERSION", version)
    path = "/catalogs/{catalog}/items" if method == "POST" else "/catalogs/{catalog}/items/{name}"
    operation = catalog_output.case.operation.schema[path][method]
    context = HookContext(operation=operation)
    original = deepcopy(catalog_output.response.json())
    path_parameters = {"catalog": "item-catalog"}
    if method == "PUT":
        path_parameters["name"] = "item-name"
    case = operation.Case(
        body=hooks.mutate_body(context, {"metadata": {}, "spec": {}}),
        path_parameters=path_parameters,
        media_type="application/json",
    )
    # Stateful links merge response objects after map_body has already run.
    case.body.update(linked_catalog_body(catalog_output))
    dispatch_before_call(GLOBAL_HOOK_DISPATCHER, context=context, case=case, kwargs={})

    assert case.body["metadata"]["catalog"] == "item-catalog"
    if method == "PUT":
        assert case.body["metadata"]["name"] == "item-name"
    else:
        assert case.body["metadata"]["name"] == "created-catalog"
        assert case.body["kind"] == "CatalogItem"
        assert case.body["spec"]["type"] == "container"
    assert expressions.evaluate("$response.body#/metadata/name", catalog_output) == "created-catalog"
    assert catalog_output.response.json() == original


# ---------------------------------------------------------------------------
# GET /devices/{name}/logs is always asked about a device that does not exist
# ---------------------------------------------------------------------------
_DEVICE_LOGS_SPEC = {
    "openapi": "3.0.3",
    "info": {"title": "device logs", "version": "v1beta1"},
    "paths": {
        "/devices/{name}/logs": {
            "get": {
                "operationId": "getDeviceLogs",
                "parameters": [
                    {"name": "name", "in": "path", "required": True,
                     "schema": {"type": "string"}},
                    {"name": "source", "in": "query", "required": True,
                     "schema": {"type": "string"}},
                ],
                "responses": {"200": {"description": "OK"}},
            }
        },
        "/devices/{name}": {
            "get": {
                "operationId": "getDevice",
                "parameters": [
                    {"name": "name", "in": "path", "required": True,
                     "schema": {"type": "string"}},
                ],
                "responses": {"200": {"description": "OK"}},
            }
        },
    },
}


@pytest.fixture
def v1beta1_logs_hook():
    """Import the v1beta1 hooks without leaving their version registration behind.

    Importing the module calls register_version, which writes the shared
    common.hooks.VERSION that every suite's tests read. These tests run in all
    three suites, so the value is restored and nothing here depends on the
    order tests are collected in.
    """
    previous = hooks.VERSION
    from core.v1beta1 import hooks as v1beta1_hooks
    hooks.VERSION = previous
    try:
        yield v1beta1_hooks
    finally:
        hooks.VERSION = previous


def _dispatch_get(path, path_parameters, query=None):
    """Run the registered before_call hooks over one generated GET case."""
    schema_obj = schemathesis.openapi.from_dict(_DEVICE_LOGS_SPEC)
    operation = schema_obj[path]["GET"]
    case = operation.Case(path_parameters=dict(path_parameters), query=dict(query or {}))
    dispatch_before_call(GLOBAL_HOOK_DISPATCHER, context=HookContext(operation=operation),
                         case=case, kwargs={})
    return case


def test_device_logs_calls_target_a_device_that_was_never_created(v1beta1_logs_hook):
    case = _dispatch_get("/devices/{name}/logs", {"name": "st-created-device"},
                         {"source": "journal", "tailLines": "5"})

    assert case.path_parameters["name"] == v1beta1_logs_hook.ABSENT_DEVICE_NAME
    assert case.path_parameters["name"] != "st-created-device"
    # The generated query is what exercises request validation; the hook must
    # not touch it.
    assert case.query == {"source": "journal", "tailLines": "5"}


def test_device_logs_absent_name_is_a_valid_resource_name(v1beta1_logs_hook):
    """The name must be legal, so the service answers 404 and not 400."""
    assert hooks._RFC1123_RE.match(v1beta1_logs_hook.ABSENT_DEVICE_NAME)
    assert len(v1beta1_logs_hook.ABSENT_DEVICE_NAME) <= 253


def test_other_device_operations_keep_their_generated_name(v1beta1_logs_hook):
    """The rewrite is scoped to the logs operation and nothing else."""
    case = _dispatch_get("/devices/{name}", {"name": "st-created-device"})

    assert case.path_parameters["name"] == "st-created-device"
