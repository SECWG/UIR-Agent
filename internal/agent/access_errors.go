package agent

func accessFailureHint(code string) string {
	switch code {
	case "JOIN_AUTH_FAILED":
		return "connection code is invalid or belongs to another platform; generate a new connection command"
	case "JOIN_CODE_EXPIRED":
		return "connection code expired; generate a new connection command"
	case "JOIN_CODE_REVOKED":
		return "connection code was disabled; generate a new connection command"
	case "JOIN_CODE_DELETED":
		return "connection code was deleted or cleared; generate a new connection command"
	case "JOIN_CODE_EXHAUSTED":
		return "connection code has reached its device limit; generate a new connection command"
	case "DEVICE_DELETED":
		return "device record was deleted; resolve the device record in the platform before retrying"
	case "DEVICE_DISABLED":
		return "device is disabled; restore its authorization in the platform before retrying"
	case "DEVICE_IDENTITY_MISMATCH":
		return "saved device credentials do not match; use a newly generated connection command and keep the same data directory"
	case "DEVICE_AUTH_FAILED", "CREDENTIAL_CHANGED", "CREDENTIAL_EXPIRED":
		return "device credentials are no longer accepted; check device authorization and use a new connection command to recover its identity"
	case "DEVICE_REENROLLMENT_CODE_REQUIRED":
		return "this code predates the uninstall request; generate a new connection command after uninstall completes"
	case "AGENT_UNINSTALL_PENDING":
		return "device uninstall is still in progress; waiting for cleanup to finish"
	case "AGENT_CONNECTING":
		return "another instance is completing its connection; waiting without taking over"
	case "AGENT_CONNECTION_RELEASING":
		return "the previous connection is being checked or released; retrying without taking over"
	case "DEVICE_IDENTITY_CONFLICT":
		return "saved identity belongs to a different OS installation; for a cloned device, use a separate empty --data-dir and a new connection code"
	case "DEVICE_INSTALLATION_IN_USE":
		return "installation identifiers match an online device; if this is the same device, stop its existing Agent; for a cloned system, use a unique hostname and a separate empty --data-dir"
	case "DEVICE_RECOVERY_TASKS_PENDING", "DEVICE_RECOVERY_IN_USE":
		return "identity recovery is blocked by unfinished work; resolve the pending tasks in the platform before retrying"
	case "DEVICE_RECOVERY_ONLINE", "AGENT_ALREADY_ONLINE":
		return "device is already online; keep the existing instance"
	case "DEVICE_IDENTITY_AMBIGUOUS":
		return "multiple device records match this machine; resolve the duplicate records in the platform"
	case "INVALID_CONNECTION_CONFIRMATION":
		return "platform startup confirmation is invalid; check that the platform and Agent versions match"
	case "CONTROL_ACCESS_REVOKED":
		return "platform revoked this connection; check device authorization before retrying"
	}
	return ""
}

func deviceIdentityRefused(code string) bool {
	switch code {
	case "DEVICE_AUTH_FAILED", "DEVICE_DELETED", "DEVICE_DISABLED", "DEVICE_IDENTITY_MISMATCH", "DEVICE_IDENTITY_CONFLICT", "DEVICE_INSTALLATION_IN_USE":
		return true
	}
	return false
}
