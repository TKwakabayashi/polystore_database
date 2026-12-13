MATCH p=(a:Person {id: $personId})-[:KNOWS*]-(f:Person)
WHERE a <> f AND all(n IN nodes(p) WHERE n.gender = $gender)
WITH DISTINCT f
RETURN f.id
