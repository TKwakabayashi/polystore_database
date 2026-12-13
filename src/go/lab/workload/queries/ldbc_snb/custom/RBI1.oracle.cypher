MATCH (a:Person {id: $personId}), (b:Person {id: $otherId})
MATCH p = shortestPath((a)-[:KNOWS*]-(b))
WHERE all(n IN nodes(p) WHERE n.gender = $gender)
RETURN a.id, b.id, length(p) AS d
