MATCH p=(a:Person {id: $personId})-[:KNOWS*1..4]-(f:Person)
WHERE a <> f AND size([n IN nodes(p) WHERE n.gender = $gender]) <= 1
WITH DISTINCT f
RETURN f.id
