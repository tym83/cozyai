-- Additive projection of APIKey.spec.agentPolicy. Empty preserves ordinary keys.
-- Keeping the binding on the authenticated key prevents policy deletion from
-- turning an agent credential into an unrestricted inference credential.
ALTER TABLE api_keys ADD COLUMN agent_policy text NOT NULL DEFAULT '';
ALTER TABLE api_keys ADD CONSTRAINT api_keys_agent_policy_length CHECK (length(agent_policy) <= 253);
