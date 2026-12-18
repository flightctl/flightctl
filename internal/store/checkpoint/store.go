package checkpoint

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"time"

	"github.com/flightctl/flightctl/internal/flterrors"
	"github.com/flightctl/flightctl/internal/store/model"
	"github.com/sirupsen/logrus"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type Store interface {
	InitialMigration(ctx context.Context) error
	Set(ctx context.Context, consumer string, key string, value []byte) error
	CompareAndSet(ctx context.Context, consumer, key string, previous, next []byte) (bool, error)
	Get(ctx context.Context, consumer string, key string) ([]byte, error)
	GetDatabaseTime(ctx context.Context) (time.Time, error)
}

type CheckpointStore struct {
	dbHandler *gorm.DB
	log       logrus.FieldLogger
}

// Make sure we conform to the Store interface
var _ Store = (*CheckpointStore)(nil)

func NewCheckpointStore(db *gorm.DB, log logrus.FieldLogger) Store {
	return &CheckpointStore{dbHandler: db, log: log}
}

func (s *CheckpointStore) getDB(ctx context.Context) *gorm.DB {
	return s.dbHandler.WithContext(ctx)
}

func (s *CheckpointStore) InitialMigration(ctx context.Context) error {
	db := s.getDB(ctx)
	return db.AutoMigrate(&model.Checkpoint{})
}

func (s *CheckpointStore) Set(ctx context.Context, consumer string, key string, value []byte) error {
	encoded, err := encodeValue(value)
	if err != nil {
		return err
	}
	checkpoint := model.Checkpoint{Consumer: consumer, Key: key, Value: encoded}
	return s.getDB(ctx).Save(&checkpoint).Error
}

// CompareAndSet updates a matching logical value or inserts when previous is nil.
func (s *CheckpointStore) CompareAndSet(ctx context.Context, consumer, key string, previous, next []byte) (bool, error) {
	encoded, err := encodeValue(next)
	if err != nil {
		return false, err
	}
	if previous == nil {
		checkpoint := model.Checkpoint{Consumer: consumer, Key: key, Value: encoded}
		result := s.getDB(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(&checkpoint)
		return result.RowsAffected == 1, result.Error
	}

	var current model.Checkpoint
	if err := s.getDB(ctx).Take(&current, "consumer = ? AND key = ?", consumer, key).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return false, nil
		}
		return false, err
	}
	value, err := decodeValue(current.Value)
	if err != nil || !bytes.Equal(value, previous) {
		return false, err
	}
	// Use the stored bytes as the write condition so concurrent writes and compression differences are accounted for.
	result := s.getDB(ctx).Model(&model.Checkpoint{}).
		Where("consumer = ? AND key = ? AND value = ?", consumer, key, current.Value).
		Update("value", encoded)
	return result.RowsAffected == 1, result.Error
}

func (s *CheckpointStore) Get(ctx context.Context, consumer string, key string) ([]byte, error) {
	var checkpoint model.Checkpoint
	result := s.getDB(ctx).Take(&checkpoint, "consumer = ? AND key = ?", consumer, key)
	if result.Error != nil {
		if errors.Is(result.Error, gorm.ErrRecordNotFound) {
			return nil, flterrors.ErrResourceNotFound
		}
		return nil, result.Error
	}
	return decodeValue(checkpoint.Value)
}

func encodeValue(value []byte) ([]byte, error) {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(value); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func decodeValue(value []byte) ([]byte, error) {
	zr, err := gzip.NewReader(bytes.NewReader(value))
	if err != nil {
		return nil, err
	}
	decompressed, err := io.ReadAll(zr)
	if err != nil {
		return nil, err
	}
	if err := zr.Close(); err != nil {
		return nil, err
	}

	return decompressed, nil
}

func (s *CheckpointStore) GetDatabaseTime(ctx context.Context) (time.Time, error) {
	var dbTime time.Time
	err := s.getDB(ctx).Raw("SELECT now()").Scan(&dbTime).Error
	return dbTime, err
}
