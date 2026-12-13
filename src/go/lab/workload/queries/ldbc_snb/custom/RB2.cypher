MATCH p=(a:Person {id: $personId})-[:KNOWS*1..4]-(f:Person)
WHERE a <> f
WITH DISTINCT f
RETURN f.id
