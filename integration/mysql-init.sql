-- Run once by the mysql and mariadb images on first start (mounted into
-- /docker-entrypoint-initdb.d by docker-compose.yml). The image gives
-- MYSQL_USER rights on its own database only; the tests that create an
-- account for a tenant view, and the one that reads the time-zone
-- tables, need what scripts/local-servers.sh grants: everything.
GRANT ALL ON *.* TO 'drops'@'%' WITH GRANT OPTION;
