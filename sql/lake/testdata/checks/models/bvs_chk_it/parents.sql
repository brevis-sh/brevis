/* brevis
materialized: table
*/
-- A NULL IN THE PARENT, on purpose, as in brevis-sql's fixture: a
-- `relationships` written with NOT IN would pass whenever this column holds
-- one.
SELECT 'c1' AS customer_id
UNION ALL SELECT 'c2'
UNION ALL SELECT NULLIF('c1', 'c1')
