# 功能概览

CBS 是纯 Go 的 Cloud Backed SQLite 实现，提供标准 `database/sql` 驱动，兼容 SQLite 文件格式，并支持本地文件、`file:` URI、内存和本地目录/S3/CloudBase/GCS/Azure 容器。

主要能力包括：

- SQL 查询：JOIN、子查询、CTE、窗口函数、聚合、复合查询和 RETURNING；
- DDL/DML：表、索引、视图、触发器、ALTER TABLE、UPSERT、外键、生成列、STRICT、WITHOUT ROWID、VACUUM；
- 存储：B-Tree、WAL、崩溃恢复、页面缓存、排序器、VFS 和容器块存储；
- 扩展：FTS3/4/5、R-Tree、JSON1/JSONB；
- 云后端：本地文件系统、S3、CloudBase、GCS、Azure、OCC 多写者提交、共享只读 daemon 和块回收。

SQLite 兼容性是逐项验证的实验性子集，并不宣称完整兼容。详细状态、差分证据和已知限制见：

- [兼容性审计](sqlite-compatibility.md)
- [生成的兼容性状态](sqlite-compatibility-status.md)
- [兼容性需求](compatibility/requirements.md)
- [兼容性设计](compatibility/design.md)
- [兼容性任务](compatibility/tasks.md)
