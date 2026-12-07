package relay

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

type mysqlActionImageRepo struct {
	pg *MySQLStore
}

func NewMysqlActionImageRepo(pg *MySQLStore) *mysqlActionImageRepo {
	return &mysqlActionImageRepo{pg: pg}
}

var _ actionImageRepo = (*mysqlActionImageRepo)(nil)

// PutActionImages 整批落库：**一张都不能半途落下**。
//
// 用户贴了三张图来说明一件事，只存进去两张比一张都没有更糟——他会以为自己描述清楚了。
// 所以走一个事务，要么整批进去，要么这次创建就失败并如实回报。
func (r *mysqlActionImageRepo) PutActionImages(ctx context.Context, images []ActionImage) error {
	if len(images) == 0 {
		return nil
	}
	tx, err := r.pg.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, image := range images {
		var deleting bool
		if err := tx.QueryRowContext(ctx, "SELECT storage_deleting FROM action_projects WHERE id=? AND owner=? FOR UPDATE", image.ProjectID, image.Owner).Scan(&deleting); err != nil {
			return err
		}
		if deleting {
			return errActionImageNotFound
		}
	}
	for _, image := range images {
		if strings.TrimSpace(image.ID) == "" || strings.TrimSpace(image.Owner) == "" ||
			strings.TrimSpace(image.ProjectID) == "" || len(image.Bytes) == 0 {
			return errActionImageInvalid
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO action_images
			   (id, owner, project_id, name, mime, bytes, size_bytes, created_at)
			 VALUES (?,?,?,?,?,?,?,?)`,
			image.ID, image.Owner, image.ProjectID, image.Name, image.Mime,
			image.Bytes, len(image.Bytes), image.CreatedAt,
		); err != nil {
			return err
		}
		if err := recordStorageTx(ctx, tx, storageImageEvent(image)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ListActionImages 列这场行动的图。**不取 bytes**：行动详情要的是「有几张、多大」，
// 把几 MB 的字节塞进那份 JSON 只会让整页变慢。
func (r *mysqlActionImageRepo) ListActionImages(
	ctx context.Context, owner, projectID string,
) ([]ActionImage, error) {
	rows, err := r.pg.db.QueryContext(ctx,
		`SELECT id, owner, project_id, name, mime, size_bytes, created_at
		   FROM action_images WHERE owner=? AND project_id=? ORDER BY created_at, id`,
		owner, projectID,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := make([]ActionImage, 0, 4)
	for rows.Next() {
		var image ActionImage
		if err := rows.Scan(
			&image.ID, &image.Owner, &image.ProjectID, &image.Name,
			&image.Mime, &image.Size, &image.CreatedAt,
		); err != nil {
			return nil, err
		}
		image.CreatedAt = image.CreatedAt.UTC()
		out = append(out, image)
	}
	return out, rows.Err()
}

// GetActionImage 取字节。owner 进 WHERE 而不是取出来再比——
// 少一次「忘了比」的机会，就少一条泄露别人截图的路。
func (r *mysqlActionImageRepo) GetActionImage(
	ctx context.Context, owner, id string,
) (ActionImage, error) {
	var image ActionImage
	err := r.pg.db.QueryRowContext(ctx,
		`SELECT id, owner, project_id, name, mime, bytes, size_bytes, created_at
		   FROM action_images WHERE owner=? AND id=?`, owner, id,
	).Scan(&image.ID, &image.Owner, &image.ProjectID, &image.Name,
		&image.Mime, &image.Bytes, &image.Size, &image.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return ActionImage{}, errActionImageNotFound
	}
	if err != nil {
		return ActionImage{}, err
	}
	image.CreatedAt = image.CreatedAt.UTC()
	return image, nil
}
