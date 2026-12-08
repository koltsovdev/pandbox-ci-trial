# Security

[Report suspected vulnerabilities privately](https://github.com/koltsovdev/pandbox/security/advisories/new)
through GitHub Security Advisories. Include
the version and enough detail to reproduce the issue. Remove credentials,
session cookies, and workspace contents from the report.

Pandbox controls Docker and runs development tools. Install it on a host you
trust and keep the default loopback binding for local access. If you expose the
service, use a secure transport and restrict access to the intended owner.

The installer creates and protects the key used to encrypt provider credentials.
Keep it with your installation backups. Losing it makes those credentials
unreadable. Keep the initial password and installer output private.

Use scoped API tokens for external clients. Keep the Docker socket and the
installation's internal Docker network out of reach of untrusted services.

See the [installation guide](deploy/README.md) for the supported host setup.
