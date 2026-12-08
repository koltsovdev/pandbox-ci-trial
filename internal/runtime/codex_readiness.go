package runtime

const CodexFileCredentialStore = `cli_auth_credentials_store="file"`

func CodexAuthArgv(arguments ...string) []string {
	result := []string{"codex", "-c", CodexFileCredentialStore}
	return append(result, arguments...)
}
