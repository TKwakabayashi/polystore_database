MATCH (a:Person {id: $personId}), (b:Person {id: $otherId})
MATCH p=(a)-[:KNOWS*]-(b)
WHERE all(n IN nodes(p) WHERE n.gender = $gender)
WITH a, b, length(p) AS len
WITH a, b, min(len) AS d
RETURN a.id, b.id, d
