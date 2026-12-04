-- One embedding per chunk, from the single embedding model the installer pins
-- (bge-base-en-v1.5, 768 dimensions). The dimension is part of the schema on
-- purpose: swapping to a model of another size is a new migration that clears
-- this table, not a runtime setting. Needs the pgvector extension.
CREATE EXTENSION IF NOT EXISTS vector;

CREATE TABLE chunk_embeddings (
	chunk_id  bigint PRIMARY KEY REFERENCES chunks (id) ON DELETE CASCADE,
	-- Copied from the chunk so a search can filter by the caller's volumes
	-- without joining; a chunk never changes volume.
	volume_id bigint NOT NULL,
	emb       vector(768) NOT NULL
);

CREATE INDEX chunk_embeddings_volume ON chunk_embeddings (volume_id);

-- Approximate nearest neighbours by cosine distance.
CREATE INDEX chunk_embeddings_hnsw ON chunk_embeddings USING hnsw (emb vector_cosine_ops);
