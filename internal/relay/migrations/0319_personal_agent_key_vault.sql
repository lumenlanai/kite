-- Personal DSH vault. Only the relay data-encryption key can open ciphertext.
CREATE TABLE IF NOT EXISTS personal_agent_key_vault (
  owner VARCHAR(128) NOT NULL,
  agent VARCHAR(32) NOT NULL,
  binding_id VARCHAR(64) NOT NULL,
  vault_version BIGINT UNSIGNED NOT NULL,
  ciphertext BLOB NULL,
  PRIMARY KEY (owner, agent)
) ENGINE=InnoDB;
