package tools

import (
	"context"
	"errors"
	"time"
)

func catalogFailure(err error, key ComponentCatalogKey, now time.Time) CatalogFailure {
	var provider *ProviderError
	if errors.As(err, &provider) {
		failure := provider.Failure
		failure.OccurredAt = now
		return failure
	}
	return discoveryCatalogFailure(err, key, now)
}

func discoveryCatalogFailure(err error, key ComponentCatalogKey, now time.Time) CatalogFailure {
	var operation *discoveryOperationError
	var mise *MiseCommandError
	hasMise := errors.As(err, &mise)
	if errors.As(err, &operation) && (!hasMise || mise.Backend != "core:python") {
		return CatalogFailure{Provider: key.Source, Code: operation.Diagnostic.Cause, Stage: "discovery", Retryable: operation.Retryable, Message: "Version discovery failed at " + operation.Diagnostic.Operation + ".", OccurredAt: now, Operation: &operation.Diagnostic}
	}
	if hasMise {
		return miseCatalogFailure(mise, operation, key, now)
	}
	return unknownCatalogFailure(err, key, now)
}

func miseCatalogFailure(mise *MiseCommandError, operation *discoveryOperationError, key ComponentCatalogKey, now time.Time) CatalogFailure {
	code, retryable := miseCatalogOutcome(mise)
	diagnostic := &DiscoveryOperation{Operation: "mise." + mise.Stage, Cause: mise.Kind}
	if operation != nil {
		diagnostic = &operation.Diagnostic
	}
	return CatalogFailure{Provider: key.Source, Stage: mise.Stage, Retryable: retryable, OccurredAt: now, Code: code, HTTPStatus: mise.HTTPStatus, Operation: diagnostic, Message: catalogFailureMessage(key.ID, code)}
}

func miseCatalogOutcome(mise *MiseCommandError) (string, bool) {
	switch mise.Kind {
	case miseFailureDependency:
		return "executor_dependency_missing", false
	case miseFailureLaunch:
		return "executor_unavailable", false
	case miseFailureTimeout:
		return "upstream_timeout", true
	case miseFailureUpstream:
		if mise.HTTPStatus != 0 && !mise.Transient {
			return "upstream_rejected", false
		}
		return "upstream_unavailable", true
	case miseFailureResponse:
		return "provider_response_invalid", false
	case "cancelled":
		return "catalog_cancelled", false
	default:
		return "mise_command_failed", true
	}
}

func unknownCatalogFailure(err error, key ComponentCatalogKey, now time.Time) CatalogFailure {
	code, retryable := "discovery_unknown", true
	if errors.Is(err, context.DeadlineExceeded) {
		code = "deadline"
	}
	if errors.Is(err, context.Canceled) {
		code, retryable = "canceled", false
	}
	return CatalogFailure{Provider: key.Source, Code: code, Stage: "discovery", Retryable: retryable, Message: "Versions could not be refreshed.", OccurredAt: now, Operation: &DiscoveryOperation{Operation: key.Kind + ".discover", Cause: code}}
}

var catalogFailureMessages = map[string]string{
	"executor_unavailable":      "The catalog worker cannot run the version command.",
	"provider_response_invalid": "The version provider returned an invalid response.",
	"upstream_timeout":          "The version request exceeded its time limit.",
	"upstream_unavailable":      "The version provider is temporarily unavailable.",
	"upstream_rejected":         "The version provider rejected the request.",
	"catalog_cancelled":         "The version request was canceled.",
	"mise_command_failed":       "The catalog worker could not complete the version command.",
}

func catalogFailureMessage(component, code string) string {
	if code == "executor_dependency_missing" {
		if component == "python" {
			return "Python versions are unavailable because the catalog worker is missing a required dependency."
		}
		return "Versions are unavailable because the catalog worker is missing a required dependency."
	}
	if message, ok := catalogFailureMessages[code]; ok {
		return message
	}
	return "Versions could not be refreshed."
}
