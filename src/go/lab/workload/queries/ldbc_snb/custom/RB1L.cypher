MATCH p=(a:Person {id: $personId})-[:KNOWS*]-(f:Person)
WHERE a <> f
WITH DISTINCT f
RETURN f.id
