# Security

## Report a vulnerability

Please report it privately. On the page [Security](https://github.com/JosephkPaul/agent-governance/security) of this repository, choose *Report a vulnerability*. If you do not see the button, open an issue that only asks for a private contact, without any details of the problem.

It helps if you describe

- the version (`agentgov version`) and how it is installed,
- what an attacker needs, such as an agent key or an account with a certain role,
- what they gain, and the steps to reproduce it.

We confirm a report within a week, keep you informed, and name you in the release notes if you like. Please give us time to publish a correction before you write about it.

## Supported versions

Corrections are made for the latest release. Before version 1.0, updating to it is the way to get them.

## What counts

The platform promises that an agent cannot do more than its registration, the rules, and the approvals of people allow, that a stop reaches every agent, and that nobody can change the audit log unnoticed. Everything that breaks one of these promises is a vulnerability. So is access to the admin API without an account or with too low a role, and a way to read stored credentials.

[What is not covered](docs/security.md#what-is-not-covered) lists known limits. Reports about them are welcome as normal issues.

## Check a release

Every archive carries an attestation of the workflow that built it:

```sh
gh attestation verify agentgov_v0.1.0_linux_amd64.tar.gz --repo JosephkPaul/agent-governance
```
