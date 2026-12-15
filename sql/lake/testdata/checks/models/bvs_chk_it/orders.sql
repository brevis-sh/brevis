/* brevis
materialized: table
tests:
  - not_null: [order_id]
  - unique: [order_id]
  - accepted_values: {column: status, values: [placed, shipped]}
  - relationships: {column: customer_id, to: bvs_chk_it.parents, field: customer_id}
*/
-- brevis-sql's own check fixture (sql/internal/check/testdata/project), as
-- tables: a lake builds no view. One planted violation of each kind, and the
-- answers must be the ones Postgres gives.
SELECT 'A' AS order_id, 'placed' AS status, 'c1' AS customer_id
UNION ALL SELECT 'A', 'shipped', 'c2'
UNION ALL SELECT NULLIF('A', 'A'), 'placed', 'c1'
UNION ALL SELECT 'B', 'lost', 'c1'
UNION ALL SELECT 'C', 'placed', 'c9'
