MATCH p=(a:Person {id: $personId})-[:KNOWS*1..4]-(f:Person)
WHERE a <> f
  AND all(i IN range(0, length(p) - 2) WHERE relationships(p)[i].creationDate < relationships(p)[i + 1].creationDate)
WITH DISTINCT f
RETURN f.id
