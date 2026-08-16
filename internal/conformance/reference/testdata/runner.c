/* getline() and ssize_t are POSIX.1-2008; expose them even under -std=c99,
   where glibc's headers would otherwise hide them (Linux). */
#define _POSIX_C_SOURCE 200809L

#include "sqlite3.h"

#include <errno.h>
#include <inttypes.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/types.h>

/* MinGW provides no getline(); provide a small replacement so the runner
   can be compiled on Windows with any available C compiler. */
#if defined(_WIN32)
static ssize_t getline(char **line, size_t *capacity, FILE *stream) {
  int ch;
  size_t length = 0;
  if (*line == NULL) {
    *capacity = 256;
    *line = (char *)malloc(*capacity);
    if (*line == NULL) return -1;
  }
  while ((ch = fgetc(stream)) != EOF) {
    if (length + 1 >= *capacity) {
      size_t next = *capacity * 2;
      char *grown = (char *)realloc(*line, next);
      if (grown == NULL) return -1;
      *line = grown;
      *capacity = next;
    }
    (*line)[length++] = (char)ch;
    if (ch == '\n') break;
  }
  if (length == 0 && ch == EOF) return -1;
  (*line)[length] = '\0';
  return (ssize_t)length;
}
#endif

#define MAX_PREPARED 128

typedef struct Prepared {
  int handle;
  sqlite3_stmt *stmt;
} Prepared;

typedef struct Runner {
  sqlite3 *control;
  sqlite3 *db;
  char *path;
  int open_flags;
  int next_handle;
  Prepared prepared[MAX_PREPARED];
} Runner;

static void str_json(sqlite3_str *out, const unsigned char *value, int length) {
  int i;
  sqlite3_str_appendchar(out, 1, '"');
  for (i = 0; i < length; i++) {
    unsigned char c = value[i];
    switch (c) {
      case '"': sqlite3_str_appendall(out, "\\\""); break;
      case '\\': sqlite3_str_appendall(out, "\\\\"); break;
      case '\b': sqlite3_str_appendall(out, "\\b"); break;
      case '\f': sqlite3_str_appendall(out, "\\f"); break;
      case '\n': sqlite3_str_appendall(out, "\\n"); break;
      case '\r': sqlite3_str_appendall(out, "\\r"); break;
      case '\t': sqlite3_str_appendall(out, "\\t"); break;
      default:
        if (c < 0x20) {
          sqlite3_str_appendf(out, "\\u%04x", (unsigned int)c);
        } else {
          sqlite3_str_appendchar(out, 1, (char)c);
        }
    }
  }
  sqlite3_str_appendchar(out, 1, '"');
}

static void str_cjson(sqlite3_str *out, const char *value) {
  if (value == NULL) {
    sqlite3_str_appendall(out, "null");
    return;
  }
  str_json(out, (const unsigned char *)value, (int)strlen(value));
}

static void str_hex(sqlite3_str *out, const unsigned char *value, int length) {
  static const char digits[] = "0123456789abcdef";
  int i;
  sqlite3_str_appendchar(out, 1, '"');
  for (i = 0; i < length; i++) {
    char pair[2];
    pair[0] = digits[value[i] >> 4];
    pair[1] = digits[value[i] & 0x0f];
    sqlite3_str_append(out, pair, 2);
  }
  sqlite3_str_appendchar(out, 1, '"');
}

static char *json_text(sqlite3 *control, const char *json, const char *path) {
  sqlite3_stmt *stmt = NULL;
  char *result = NULL;
  const unsigned char *text;
  int length;
  if (sqlite3_prepare_v2(control, "SELECT json_extract(?1,?2)", -1, &stmt, NULL) != SQLITE_OK) return NULL;
  sqlite3_bind_text(stmt, 1, json, -1, SQLITE_STATIC);
  sqlite3_bind_text(stmt, 2, path, -1, SQLITE_STATIC);
  if (sqlite3_step(stmt) == SQLITE_ROW && sqlite3_column_type(stmt, 0) != SQLITE_NULL) {
    text = sqlite3_column_text(stmt, 0);
    length = sqlite3_column_bytes(stmt, 0);
    result = sqlite3_malloc64((sqlite3_uint64)length + 1);
    if (result != NULL) {
      memcpy(result, text, (size_t)length);
      result[length] = 0;
    }
  }
  sqlite3_finalize(stmt);
  return result;
}

static sqlite3_int64 json_int(sqlite3 *control, const char *json, const char *path, sqlite3_int64 fallback) {
  sqlite3_stmt *stmt = NULL;
  sqlite3_int64 result = fallback;
  if (sqlite3_prepare_v2(control, "SELECT json_extract(?1,?2)", -1, &stmt, NULL) != SQLITE_OK) return fallback;
  sqlite3_bind_text(stmt, 1, json, -1, SQLITE_STATIC);
  sqlite3_bind_text(stmt, 2, path, -1, SQLITE_STATIC);
  if (sqlite3_step(stmt) == SQLITE_ROW && sqlite3_column_type(stmt, 0) != SQLITE_NULL) {
    result = sqlite3_column_int64(stmt, 0);
  }
  sqlite3_finalize(stmt);
  return result;
}

static int json_valid(sqlite3 *control, const char *json) {
  sqlite3_stmt *stmt = NULL;
  int valid = 0;
  if (sqlite3_prepare_v2(control, "SELECT json_valid(?1)", -1, &stmt, NULL) != SQLITE_OK) return 0;
  sqlite3_bind_text(stmt, 1, json, -1, SQLITE_STATIC);
  if (sqlite3_step(stmt) == SQLITE_ROW) valid = sqlite3_column_int(stmt, 0);
  sqlite3_finalize(stmt);
  return valid;
}

static unsigned char from_hex_digit(char c, int *ok) {
  if (c >= '0' && c <= '9') return (unsigned char)(c - '0');
  if (c >= 'a' && c <= 'f') return (unsigned char)(c - 'a' + 10);
  if (c >= 'A' && c <= 'F') return (unsigned char)(c - 'A' + 10);
  *ok = 0;
  return 0;
}

static unsigned char *decode_hex(const char *hex, int *length) {
  size_t n;
  size_t i;
  unsigned char *result;
  int ok = 1;
  if (hex == NULL) return NULL;
  n = strlen(hex);
  if ((n & 1) != 0 || n > INT32_MAX * 2u) return NULL;
  result = sqlite3_malloc64((sqlite3_uint64)(n / 2) + 1);
  if (result == NULL) return NULL;
  for (i = 0; i < n; i += 2) {
    unsigned char hi = from_hex_digit(hex[i], &ok);
    unsigned char lo = from_hex_digit(hex[i + 1], &ok);
    result[i / 2] = (unsigned char)((hi << 4) | lo);
  }
  if (!ok) {
    sqlite3_free(result);
    return NULL;
  }
  *length = (int)(n / 2);
  return result;
}

static void finalize_prepared(Runner *runner) {
  int i;
  for (i = 0; i < MAX_PREPARED; i++) {
    if (runner->prepared[i].stmt != NULL) {
      sqlite3_finalize(runner->prepared[i].stmt);
      runner->prepared[i].stmt = NULL;
      runner->prepared[i].handle = 0;
    }
  }
}

static void close_database(Runner *runner) {
  finalize_prepared(runner);
  if (runner->db != NULL) {
    sqlite3_close_v2(runner->db);
    runner->db = NULL;
  }
}

static int open_database(Runner *runner, const char *path, int flags) {
  int rc;
  close_database(runner);
  rc = sqlite3_open_v2(path, &runner->db, flags, NULL);
  if (runner->db != NULL) sqlite3_extended_result_codes(runner->db, 1);
  if (rc != SQLITE_OK) return rc;
  sqlite3_free(runner->path);
  runner->path = sqlite3_mprintf("%s", path);
  runner->open_flags = flags;
  return SQLITE_OK;
}

static void emit_string(const char *value) {
  sqlite3_str *out = sqlite3_str_new(NULL);
  char *finished;
  str_cjson(out, value);
  finished = sqlite3_str_finish(out);
  if (finished != NULL) {
    fputs(finished, stdout);
    sqlite3_free(finished);
  }
}

static void emit_error(sqlite3_int64 id, sqlite3 *db, int rc, const char *message) {
  sqlite3_str *out = sqlite3_str_new(NULL);
  char *finished;
  int extended = db == NULL ? rc : sqlite3_extended_errcode(db);
  const char *detail = message != NULL ? message : (db == NULL ? sqlite3_errstr(rc) : sqlite3_errmsg(db));
  sqlite3_str_appendf(out, "{\"id\":%lld,\"ok\":false,\"code\":%d,\"extended_code\":%d,\"message\":", id, rc & 0xff, extended);
  str_cjson(out, detail);
  sqlite3_str_appendall(out, "}\n");
  finished = sqlite3_str_finish(out);
  if (finished != NULL) {
    fputs(finished, stdout);
    sqlite3_free(finished);
  }
  fflush(stdout);
}

static void append_column_metadata(sqlite3_str *out, sqlite3_stmt *stmt) {
  int i;
  int n = sqlite3_column_count(stmt);
  sqlite3_str_appendall(out, "\"columns\":[");
  for (i = 0; i < n; i++) {
    if (i != 0) sqlite3_str_appendchar(out, 1, ',');
    sqlite3_str_appendall(out, "{\"name\":");
    str_cjson(out, sqlite3_column_name(stmt, i));
    sqlite3_str_appendall(out, ",\"decl_type\":");
    str_cjson(out, sqlite3_column_decltype(stmt, i));
    sqlite3_str_appendall(out, ",\"database\":");
    str_cjson(out, sqlite3_column_database_name(stmt, i));
    sqlite3_str_appendall(out, ",\"table\":");
    str_cjson(out, sqlite3_column_table_name(stmt, i));
    sqlite3_str_appendall(out, ",\"origin\":");
    str_cjson(out, sqlite3_column_origin_name(stmt, i));
    sqlite3_str_appendchar(out, 1, '}');
  }
  sqlite3_str_appendchar(out, 1, ']');
}

static void append_value(sqlite3_str *out, sqlite3_stmt *stmt, int column) {
  int type = sqlite3_column_type(stmt, column);
  sqlite3_str_appendchar(out, 1, '{');
  switch (type) {
    case SQLITE_NULL:
      sqlite3_str_appendall(out, "\"type\":\"null\"");
      break;
    case SQLITE_INTEGER:
      sqlite3_str_appendf(out, "\"type\":\"integer\",\"integer\":\"%lld\"", sqlite3_column_int64(stmt, column));
      break;
    case SQLITE_FLOAT: {
      double value = sqlite3_column_double(stmt, column);
      uint64_t bits;
      memcpy(&bits, &value, sizeof(bits));
      sqlite3_str_appendf(out, "\"type\":\"real\",\"real_bits\":\"%016llx\"", (unsigned long long)bits);
      break;
    }
    case SQLITE_TEXT:
      sqlite3_str_appendall(out, "\"type\":\"text\",\"bytes_hex\":");
      str_hex(out, sqlite3_column_text(stmt, column), sqlite3_column_bytes(stmt, column));
      break;
    case SQLITE_BLOB:
      sqlite3_str_appendall(out, "\"type\":\"blob\",\"bytes_hex\":");
      str_hex(out, sqlite3_column_blob(stmt, column), sqlite3_column_bytes(stmt, column));
      break;
  }
  sqlite3_str_appendchar(out, 1, '}');
}

static int bind_request_args(Runner *runner, sqlite3_stmt *stmt, const char *json) {
  int count = (int)json_int(runner->control, json, "$.args.length", -1);
  int i;
  if (count < 0) {
    sqlite3_stmt *length_stmt = NULL;
    if (sqlite3_prepare_v2(runner->control, "SELECT coalesce(json_array_length(?1,'$.args'),0)", -1, &length_stmt, NULL) != SQLITE_OK) return SQLITE_ERROR;
    sqlite3_bind_text(length_stmt, 1, json, -1, SQLITE_STATIC);
    if (sqlite3_step(length_stmt) == SQLITE_ROW) count = sqlite3_column_int(length_stmt, 0);
    sqlite3_finalize(length_stmt);
  }
  for (i = 0; i < count; i++) {
    char path[96];
    char *type;
    char *name;
    char *value;
    int index = i + 1;
    int rc = SQLITE_OK;
    snprintf(path, sizeof(path), "$.args[%d].type", i);
    type = json_text(runner->control, json, path);
    snprintf(path, sizeof(path), "$.args[%d].name", i);
    name = json_text(runner->control, json, path);
    if (name != NULL && name[0] != 0) {
      int named = sqlite3_bind_parameter_index(stmt, name);
      if (named == 0) {
        sqlite3_free(type);
        sqlite3_free(name);
        return SQLITE_RANGE;
      }
      index = named;
    }
    if (type == NULL || strcmp(type, "null") == 0) {
      rc = sqlite3_bind_null(stmt, index);
    } else if (strcmp(type, "integer") == 0) {
      snprintf(path, sizeof(path), "$.args[%d].integer", i);
      value = json_text(runner->control, json, path);
      if (value == NULL) rc = SQLITE_MISMATCH;
      else {
        char *end = NULL;
        errno = 0;
        sqlite3_int64 integer = (sqlite3_int64)strtoll(value, &end, 10);
        if (errno != 0 || end == value || *end != 0) rc = SQLITE_MISMATCH;
        else rc = sqlite3_bind_int64(stmt, index, integer);
      }
      sqlite3_free(value);
    } else if (strcmp(type, "real") == 0) {
      uint64_t bits = 0;
      double real;
      snprintf(path, sizeof(path), "$.args[%d].real_bits", i);
      value = json_text(runner->control, json, path);
      if (value == NULL || sscanf(value, "%" SCNx64, &bits) != 1) rc = SQLITE_MISMATCH;
      else {
        memcpy(&real, &bits, sizeof(real));
        rc = sqlite3_bind_double(stmt, index, real);
      }
      sqlite3_free(value);
    } else if (strcmp(type, "text") == 0 || strcmp(type, "blob") == 0) {
      unsigned char *bytes;
      int length = 0;
      snprintf(path, sizeof(path), "$.args[%d].bytes_hex", i);
      value = json_text(runner->control, json, path);
      bytes = decode_hex(value, &length);
      if (bytes == NULL && (value == NULL || value[0] != 0)) rc = SQLITE_MISMATCH;
      else if (strcmp(type, "text") == 0) rc = sqlite3_bind_text64(stmt, index, (const char *)bytes, (sqlite3_uint64)length, sqlite3_free, SQLITE_UTF8);
      else rc = sqlite3_bind_blob64(stmt, index, bytes, (sqlite3_uint64)length, sqlite3_free);
      sqlite3_free(value);
    } else {
      rc = SQLITE_MISMATCH;
    }
    sqlite3_free(type);
    sqlite3_free(name);
    if (rc != SQLITE_OK) return rc;
  }
  return SQLITE_OK;
}

static int append_rows(sqlite3_str *out, sqlite3_stmt *stmt) {
  int rc;
  int first_row = 1;
  int columns = sqlite3_column_count(stmt);
  sqlite3_str_appendall(out, ",\"rows\":[");
  while ((rc = sqlite3_step(stmt)) == SQLITE_ROW) {
    int i;
    if (!first_row) sqlite3_str_appendchar(out, 1, ',');
    first_row = 0;
    sqlite3_str_appendchar(out, 1, '[');
    for (i = 0; i < columns; i++) {
      if (i != 0) sqlite3_str_appendchar(out, 1, ',');
      append_value(out, stmt, i);
    }
    sqlite3_str_appendchar(out, 1, ']');
  }
  sqlite3_str_appendchar(out, 1, ']');
  return rc;
}

static void finish_success(Runner *runner, sqlite3_int64 id, sqlite3_str *out) {
  char *finished;
  sqlite3_str_appendf(out, ",\"changes\":%d,\"total_changes\":%d,\"last_insert_rowid\":\"%lld\",\"autocommit\":%s}\n",
      runner->db == NULL ? 0 : sqlite3_changes(runner->db),
      runner->db == NULL ? 0 : sqlite3_total_changes(runner->db),
      runner->db == NULL ? 0 : sqlite3_last_insert_rowid(runner->db),
      runner->db == NULL || sqlite3_get_autocommit(runner->db) ? "true" : "false");
  finished = sqlite3_str_finish(out);
  if (finished == NULL) {
    emit_error(id, runner->db, SQLITE_NOMEM, NULL);
    return;
  }
  fputs(finished, stdout);
  sqlite3_free(finished);
  fflush(stdout);
}

static void discard_str(sqlite3_str *out) {
  sqlite3_free(sqlite3_str_finish(out));
}

static void execute_statement(Runner *runner, sqlite3_int64 id, sqlite3_stmt *stmt, const char *json, int finalize) {
  sqlite3_str *out;
  int rc;
  sqlite3_clear_bindings(stmt);
  sqlite3_reset(stmt);
  rc = bind_request_args(runner, stmt, json);
  if (rc != SQLITE_OK) {
    if (finalize) sqlite3_finalize(stmt);
    emit_error(id, runner->db, rc, "invalid bind arguments");
    return;
  }
  out = sqlite3_str_new(runner->control);
  sqlite3_str_appendf(out, "{\"id\":%lld,\"ok\":true,", id);
  append_column_metadata(out, stmt);
  rc = append_rows(out, stmt);
  if (rc != SQLITE_DONE) {
    discard_str(out);
    emit_error(id, runner->db, rc, NULL);
  } else {
    finish_success(runner, id, out);
  }
  if (finalize) sqlite3_finalize(stmt);
}

static Prepared *find_prepared(Runner *runner, int handle) {
  int i;
  for (i = 0; i < MAX_PREPARED; i++) {
    if (runner->prepared[i].stmt != NULL && runner->prepared[i].handle == handle) return &runner->prepared[i];
  }
  return NULL;
}

static void handle_prepare(Runner *runner, sqlite3_int64 id, const char *json) {
  char *sql = json_text(runner->control, json, "$.sql");
  sqlite3_stmt *stmt = NULL;
  const char *tail = NULL;
  int rc;
  int slot;
  sqlite3_str *out;
  if (runner->db == NULL || sql == NULL) {
    sqlite3_free(sql);
    emit_error(id, runner->db, SQLITE_MISUSE, "database is not open or SQL is missing");
    return;
  }
  rc = sqlite3_prepare_v3(runner->db, sql, -1, SQLITE_PREPARE_PERSISTENT, &stmt, &tail);
  if (rc != SQLITE_OK) {
    sqlite3_free(sql);
    emit_error(id, runner->db, rc, NULL);
    return;
  }
  while (tail != NULL && (*tail == ' ' || *tail == '\t' || *tail == '\r' || *tail == '\n' || *tail == ';')) tail++;
  if (tail != NULL && *tail != 0) {
    sqlite3_finalize(stmt);
    sqlite3_free(sql);
    emit_error(id, runner->db, SQLITE_MISUSE, "prepare requires exactly one statement");
    return;
  }
  sqlite3_free(sql);
  for (slot = 0; slot < MAX_PREPARED && runner->prepared[slot].stmt != NULL; slot++) {}
  if (slot == MAX_PREPARED) {
    sqlite3_finalize(stmt);
    emit_error(id, runner->db, SQLITE_FULL, "prepared statement table is full");
    return;
  }
  runner->prepared[slot].stmt = stmt;
  runner->prepared[slot].handle = ++runner->next_handle;
  out = sqlite3_str_new(runner->control);
  sqlite3_str_appendf(out, "{\"id\":%lld,\"ok\":true,\"handle\":%d,", id, runner->prepared[slot].handle);
  append_column_metadata(out, stmt);
  finish_success(runner, id, out);
}

static int flags_from_mode(const char *mode) {
  if (mode == NULL || strcmp(mode, "rwc") == 0) return SQLITE_OPEN_READWRITE | SQLITE_OPEN_CREATE | SQLITE_OPEN_URI;
  if (strcmp(mode, "rw") == 0) return SQLITE_OPEN_READWRITE | SQLITE_OPEN_URI;
  if (strcmp(mode, "ro") == 0) return SQLITE_OPEN_READONLY | SQLITE_OPEN_URI;
  return 0;
}

static int process_line(Runner *runner, const char *json) {
  sqlite3_int64 id = json_int(runner->control, json, "$.id", 0);
  char *op;
  if (!json_valid(runner->control, json)) {
    emit_error(id, runner->control, SQLITE_ERROR, "invalid JSON request");
    return 1;
  }
  op = json_text(runner->control, json, "$.op");
  if (op == NULL) {
    emit_error(id, runner->control, SQLITE_MISUSE, "request op is required");
    return 1;
  }
  if (strcmp(op, "open") == 0) {
    char *path = json_text(runner->control, json, "$.path");
    char *mode = json_text(runner->control, json, "$.mode");
    int flags = flags_from_mode(mode);
    int rc = path == NULL || flags == 0 ? SQLITE_MISUSE : open_database(runner, path, flags);
    sqlite3_free(path);
    sqlite3_free(mode);
    if (rc != SQLITE_OK) emit_error(id, runner->db, rc, NULL);
    else {
      sqlite3_str *out = sqlite3_str_new(runner->control);
      sqlite3_str_appendf(out, "{\"id\":%lld,\"ok\":true,\"columns\":[],\"rows\":[]", id);
      finish_success(runner, id, out);
    }
  } else if (strcmp(op, "close") == 0) {
    sqlite3_str *out = sqlite3_str_new(runner->control);
    close_database(runner);
    sqlite3_str_appendf(out, "{\"id\":%lld,\"ok\":true,\"columns\":[],\"rows\":[]", id);
    finish_success(runner, id, out);
  } else if (strcmp(op, "reopen") == 0) {
    char *path = runner->path == NULL ? NULL : sqlite3_mprintf("%s", runner->path);
    int flags = runner->open_flags;
    int rc = path == NULL ? SQLITE_MISUSE : open_database(runner, path, flags);
    sqlite3_free(path);
    if (rc != SQLITE_OK) emit_error(id, runner->db, rc, NULL);
    else {
      sqlite3_str *out = sqlite3_str_new(runner->control);
      sqlite3_str_appendf(out, "{\"id\":%lld,\"ok\":true,\"columns\":[],\"rows\":[]", id);
      finish_success(runner, id, out);
    }
  } else if (strcmp(op, "exec") == 0 || strcmp(op, "query") == 0) {
    char *sql = json_text(runner->control, json, "$.sql");
    sqlite3_stmt *stmt = NULL;
    const char *tail = NULL;
    int rc = runner->db == NULL || sql == NULL ? SQLITE_MISUSE : sqlite3_prepare_v2(runner->db, sql, -1, &stmt, &tail);
    if (rc != SQLITE_OK) emit_error(id, runner->db, rc, NULL);
    else execute_statement(runner, id, stmt, json, 1);
    sqlite3_free(sql);
  } else if (strcmp(op, "prepare") == 0) {
    handle_prepare(runner, id, json);
  } else if (strcmp(op, "step") == 0) {
    int handle = (int)json_int(runner->control, json, "$.handle", 0);
    Prepared *prepared = find_prepared(runner, handle);
    if (prepared == NULL) emit_error(id, runner->db, SQLITE_MISUSE, "unknown prepared handle");
    else execute_statement(runner, id, prepared->stmt, json, 0);
  } else if (strcmp(op, "reset") == 0) {
    int handle = (int)json_int(runner->control, json, "$.handle", 0);
    Prepared *prepared = find_prepared(runner, handle);
    if (prepared == NULL) emit_error(id, runner->db, SQLITE_MISUSE, "unknown prepared handle");
    else {
      sqlite3_str *out = sqlite3_str_new(runner->control);
      int rc = sqlite3_reset(prepared->stmt);
      sqlite3_clear_bindings(prepared->stmt);
      if (rc != SQLITE_OK) {
        discard_str(out);
        emit_error(id, runner->db, rc, NULL);
      } else {
        sqlite3_str_appendf(out, "{\"id\":%lld,\"ok\":true,\"columns\":[],\"rows\":[]", id);
        finish_success(runner, id, out);
      }
    }
  } else if (strcmp(op, "finalize") == 0) {
    int handle = (int)json_int(runner->control, json, "$.handle", 0);
    Prepared *prepared = find_prepared(runner, handle);
    if (prepared == NULL) emit_error(id, runner->db, SQLITE_MISUSE, "unknown prepared handle");
    else {
      sqlite3_str *out = sqlite3_str_new(runner->control);
      sqlite3_finalize(prepared->stmt);
      prepared->stmt = NULL;
      prepared->handle = 0;
      sqlite3_str_appendf(out, "{\"id\":%lld,\"ok\":true,\"columns\":[],\"rows\":[]", id);
      finish_success(runner, id, out);
    }
  } else if (strcmp(op, "checkpoint") == 0) {
    char *mode = json_text(runner->control, json, "$.mode");
    int checkpoint_mode = SQLITE_CHECKPOINT_PASSIVE;
    int log_frames = 0;
    int checkpointed = 0;
    int rc;
    if (mode != NULL && strcmp(mode, "full") == 0) checkpoint_mode = SQLITE_CHECKPOINT_FULL;
    else if (mode != NULL && strcmp(mode, "restart") == 0) checkpoint_mode = SQLITE_CHECKPOINT_RESTART;
    else if (mode != NULL && strcmp(mode, "truncate") == 0) checkpoint_mode = SQLITE_CHECKPOINT_TRUNCATE;
    rc = runner->db == NULL ? SQLITE_MISUSE : sqlite3_wal_checkpoint_v2(runner->db, NULL, checkpoint_mode, &log_frames, &checkpointed);
    sqlite3_free(mode);
    if (rc != SQLITE_OK) emit_error(id, runner->db, rc, NULL);
    else {
      sqlite3_str *out = sqlite3_str_new(runner->control);
      sqlite3_str_appendf(out, "{\"id\":%lld,\"ok\":true,\"columns\":[],\"rows\":[],\"log_frames\":%d,\"checkpointed_frames\":%d", id, log_frames, checkpointed);
      finish_success(runner, id, out);
    }
  } else if (strcmp(op, "shutdown") == 0) {
    /* Close the database before answering: sqlite3_close on the last
    ** connection checkpoints the WAL and unlinks the -wal/-shm files, and
    ** tests must not race that deletion after seeing the response. */
    close_database(runner);
    sqlite3_str *out = sqlite3_str_new(runner->control);
    sqlite3_str_appendf(out, "{\"id\":%lld,\"ok\":true,\"columns\":[],\"rows\":[]", id);
    finish_success(runner, id, out);
    sqlite3_free(op);
    return 0;
  } else {
    emit_error(id, runner->db, SQLITE_MISUSE, "unknown operation");
  }
  sqlite3_free(op);
  return 1;
}

static void probe_json_string(const char *value) {
  sqlite3_str *out = sqlite3_str_new(NULL);
  char *finished;
  str_cjson(out, value);
  finished = sqlite3_str_finish(out);
  if (finished != NULL) {
    fputs(finished, stdout);
    sqlite3_free(finished);
  }
}

static int probe(void) {
  int i;
  printf("{\"version\":");
  probe_json_string(sqlite3_libversion());
  printf(",\"version_number\":%d,\"source_id\":", sqlite3_libversion_number());
  probe_json_string(sqlite3_sourceid());
  printf(",\"compile_options\":[");
  for (i = 0; ; i++) {
    const char *option = sqlite3_compileoption_get(i);
    if (option == NULL) break;
    if (i != 0) putchar(',');
    probe_json_string(option);
  }
  printf("]}\n");
  return 0;
}

int main(int argc, char **argv) {
  Runner runner;
  char *line = NULL;
  size_t capacity = 0;
  ssize_t length;
  memset(&runner, 0, sizeof(runner));
  if (argc == 2 && strcmp(argv[1], "--probe") == 0) return probe();
  if (argc != 1) {
    fputs("sqlite-reference-runner: expected --probe or JSON-lines on stdin\n", stderr);
    return 2;
  }
  if (sqlite3_open(":memory:", &runner.control) != SQLITE_OK) {
    fputs("sqlite-reference-runner: cannot open control database\n", stderr);
    return 1;
  }
  runner.next_handle = 1000;
  while ((length = getline(&line, &capacity, stdin)) >= 0) {
    while (length > 0 && (line[length - 1] == '\n' || line[length - 1] == '\r')) line[--length] = 0;
    if (length == 0) continue;
    if (!process_line(&runner, line)) break;
  }
  free(line);
  close_database(&runner);
  sqlite3_free(runner.path);
  sqlite3_close_v2(runner.control);
  return 0;
}
