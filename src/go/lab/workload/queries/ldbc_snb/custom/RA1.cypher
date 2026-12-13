MATCH p=(a:Person {id: $personId})-[:KNOWS*1..4]-(f:Person)
WHERE a <> f AND all(n IN nodes(p) WHERE n.gender = $gender)
WITH DISTINCT f
RETURN f.id
