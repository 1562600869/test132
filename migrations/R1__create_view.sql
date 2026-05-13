CREATE VIEW IF NOT EXISTS ${SCHEMA}_user_posts AS
SELECT u.id as user_id, u.name, u.email, p.id as post_id, p.title, p.content, p.created_at, c.id as comment_id
FROM ${SCHEMA}_users u
LEFT JOIN ${SCHEMA}_posts p ON u.id = p.user_id
LEFT JOIN ${SCHEMA}_comments c ON p.id = c.post_id;
