package store

func emailSchemaStatements(mysql bool) []string {
	if mysql {
		return []string{
			"CREATE TABLE IF NOT EXISTS account_emails(address VARBINARY(254) PRIMARY KEY, user_id BIGINT NOT NULL, primary_owner BIGINT NULL UNIQUE, CONSTRAINT account_email_user FOREIGN KEY(user_id) REFERENCES users(id) ON DELETE CASCADE, CONSTRAINT account_email_primary CHECK(primary_owner IS NULL OR primary_owner=user_id)) ENGINE=InnoDB",
			"CREATE TABLE IF NOT EXISTS email_challenges(scope_hash VARBINARY(64) PRIMARY KEY, challenge VARBINARY(43) NOT NULL UNIQUE, purpose VARBINARY(20) NOT NULL, username VARBINARY(64) NOT NULL, user_id BIGINT NULL, session_hash VARBINARY(64) NOT NULL, first_address VARBINARY(254) NOT NULL, second_address VARBINARY(254) NOT NULL, first_digest VARBINARY(64) NOT NULL, second_digest VARBINARY(64) NOT NULL, expires BIGINT NOT NULL, sent BIGINT NOT NULL, attempts INT NOT NULL, INDEX email_challenges_expiry(expires), CONSTRAINT email_challenge_user FOREIGN KEY(user_id) REFERENCES users(id) ON DELETE CASCADE) ENGINE=InnoDB",
			"CREATE TABLE IF NOT EXISTS email_rate_limits(subject VARBINARY(64) NOT NULL, window_start BIGINT NOT NULL, attempts INT NOT NULL, PRIMARY KEY(subject,window_start), INDEX email_rate_expiry(window_start)) ENGINE=InnoDB",
		}
	}
	return []string{
		"CREATE TABLE IF NOT EXISTS account_emails(address TEXT PRIMARY KEY NOT NULL, user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE, primary_owner INTEGER UNIQUE CHECK(primary_owner IS NULL OR primary_owner=user_id))",
		"CREATE INDEX IF NOT EXISTS account_email_user ON account_emails(user_id)",
		"CREATE TABLE IF NOT EXISTS email_challenges(scope_hash TEXT PRIMARY KEY NOT NULL, challenge TEXT NOT NULL UNIQUE, purpose TEXT NOT NULL, username TEXT NOT NULL, user_id INTEGER REFERENCES users(id) ON DELETE CASCADE, session_hash TEXT NOT NULL, first_address TEXT NOT NULL, second_address TEXT NOT NULL, first_digest TEXT NOT NULL, second_digest TEXT NOT NULL, expires INTEGER NOT NULL, sent INTEGER NOT NULL, attempts INTEGER NOT NULL)",
		"CREATE INDEX IF NOT EXISTS email_challenge_user ON email_challenges(user_id)",
		"CREATE INDEX IF NOT EXISTS email_challenges_expiry ON email_challenges(expires)",
		"CREATE TABLE IF NOT EXISTS email_rate_limits(subject TEXT NOT NULL, window_start INTEGER NOT NULL, attempts INTEGER NOT NULL, PRIMARY KEY(subject,window_start))",
		"CREATE INDEX IF NOT EXISTS email_rate_expiry ON email_rate_limits(window_start)",
	}
}

func emailSchemaQueries() []string {
	return []string{
		"SELECT address,user_id,primary_owner FROM account_emails LIMIT 0",
		"SELECT scope_hash,challenge,purpose,username,user_id,session_hash,first_address,second_address,first_digest,second_digest,expires,sent,attempts FROM email_challenges LIMIT 0",
		"SELECT subject,window_start,attempts FROM email_rate_limits LIMIT 0",
	}
}
