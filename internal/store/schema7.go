package store

import "errors"

func schema7Statements(mysql bool) []string {
	return append(deletionSchemaStatements(mysql), emailSchemaStatements(mysql)...)
}

func (s *Store) verifyMySQLSchema7() error {
	var tables int
	if err := s.DB.QueryRow("SELECT COUNT(*) FROM information_schema.tables WHERE table_schema=DATABASE()").Scan(&tables); err != nil || tables != 18 {
		return errors.New("MySQL account lifecycle table inventory does not match schema 7")
	}
	queries := []string{
		"SELECT user_id,previous_status,expires,completed FROM account_deletions LIMIT 0",
		"SELECT hash,user_id,csrf FROM export_sessions LIMIT 0",
		"SELECT id,user_id,session_hash,state,lease_until FROM export_attempts LIMIT 0",
		"SELECT user_id,hash,generation FROM expired_objects LIMIT 0",
	}
	for _, query := range append(queries, emailSchemaQueries()...) {
		rows, err := s.DB.Query(query)
		if err != nil {
			return errors.New("MySQL account lifecycle fields do not match schema 7")
		}
		rows.Close()
	}
	return nil
}
