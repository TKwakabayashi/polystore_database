MATCH p=(a:Person {id: $personId})-[:KNOWS*1..4]-(f:Person)
WHERE a <> f AND all(i IN range(0, length(p) - 1) WHERE NOT nodes(p)[i] IN nodes(p)[i + 1..])
WITH DISTINCT f
RETURN f.id
