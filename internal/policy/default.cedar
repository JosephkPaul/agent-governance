// Default organisation policy, written in Cedar (https://www.cedarpolicy.com).
//
// Before these rules run, the gateway has already checked that the agent is
// approved, that its registration grants the model or tool, and that the tool
// definition was reviewed. Rules can therefore only narrow what an agent may
// do. A "forbid" always wins over a "permit". A "forbid" with
// "unless { context.approved }" sends the call to a person for approval.

@id("registered-permissions")
@reason("The agent's approved registration grants this.")
permit (principal, action, resource);

@id("open-licences-only")
@reason("The licence of this model limits its use. Only open source and permissive licences are allowed.")
forbid (principal, action == Gov::Action::"use_model", resource)
unless { ["open_source", "permissive"].contains(resource.license) };

@id("sensitive-data-stays-on-own-hardware")
@reason("Agents that handle confidential or restricted data may only use models on the organisation's own hardware.")
forbid (principal, action == Gov::Action::"use_model", resource)
when { principal.data.containsAny(["confidential", "restricted"]) }
unless { resource.self_hosted };

@id("destructive-tools-need-approval")
@reason("This tool can delete or overwrite data, so a person has to approve the call.")
forbid (principal, action in Gov::Action::"call_tool", resource)
when { resource.effect == "destructive" }
unless { context.approved };

@id("high-risk-agents-need-approval-to-write")
@reason("The agent is registered as high risk, so a person has to approve every change it makes.")
forbid (principal, action in Gov::Action::"call_tool", resource)
when { principal.risk == "high" && resource.effect != "read" }
unless { context.approved };

// The rule of two: an agent that has read untrusted content and holds
// sensitive data must not also change things or send data out on its own.
@id("rule-of-two")
@reason("This session has read untrusted content and sensitive data, so a person has to approve calls that change something or reach the outside.")
forbid (principal, action in Gov::Action::"call_tool", resource)
when { context.session.untrusted && context.session.sensitive && (resource.open_world || resource.effect != "read") }
unless { context.approved };
