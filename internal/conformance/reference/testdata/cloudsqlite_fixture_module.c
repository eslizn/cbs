/* Test-only CloudSQLite module. It is compiled only into the conformance
** reference binary, never into CBS production binaries or the pinned source
** snapshot. The module serves immutable objects from a local HTTP endpoint so
** the official daemon can exercise its real dispatcher/cache/protocol path. */
#include "sqlite3.h"
#include "bcvmodule.h"
#include <string.h>

typedef struct FixtureContainer FixtureContainer;
struct FixtureContainer {
  char *zBase;
};

static void fixtureFetchCb(
  sqlite3_bcv_job *pJob,
  sqlite3_bcv_request *pReq,
  void *pApp
){
  const char *zStatus = 0;
  const unsigned char *aBody;
  const unsigned char *aHdrs;
  const char *zETag;
  int n;
  int rc = sqlite3_bcv_request_status(pReq, &zStatus);
  if( rc!=SQLITE_OK ){
    sqlite3_bcv_job_error(pJob, rc, zStatus);
    return;
  }
  aBody = sqlite3_bcv_request_body(pReq, &n);
  sqlite3_bcv_job_result(pJob, aBody, n);
  aHdrs = sqlite3_bcv_request_hdrs(pReq, &n);
  sqlite3_bcv_job_hdrs(pJob, aHdrs, n);
  zETag = sqlite3_bcv_request_header(pReq, "ETag");
  sqlite3_bcv_job_etag(pJob, zETag ? zETag : (const char*)pApp);
}

static int fixtureOpen(
  void *pCtx,
  const char **azParam,
  const char *zUser,
  const char *zAuth,
  const char *zContainer,
  sqlite3_bcv_container **pp,
  char **pzErrmsg
){
  FixtureContainer *p;
  (void)pCtx; (void)azParam; (void)zAuth; (void)zContainer; (void)pzErrmsg;
  if( zUser==0 || zUser[0]=='\0' ) return SQLITE_MISUSE;
  p = (FixtureContainer*)sqlite3_malloc(sizeof(*p));
  if( p==0 ) return SQLITE_NOMEM;
  memset(p, 0, sizeof(*p));
  p->zBase = sqlite3_mprintf("%s", zUser);
  if( p->zBase==0 ){
    sqlite3_free(p);
    return SQLITE_NOMEM;
  }
  *pp = (sqlite3_bcv_container*)p;
  return SQLITE_OK;
}

static void fixtureClose(sqlite3_bcv_container *pContainer){
  FixtureContainer *p = (FixtureContainer*)pContainer;
  if( p ){
    sqlite3_free(p->zBase);
    sqlite3_free(p);
  }
}

static void fixtureFetch(
  sqlite3_bcv_container *pContainer,
  sqlite3_bcv_job *pJob,
  const char *zFile,
  int flags,
  const void *zCond,
  int nCond
){
  FixtureContainer *p = (FixtureContainer*)pContainer;
  sqlite3_bcv_request *pReq;
  char *zUri;
  (void)flags; (void)zCond; (void)nCond;
  zUri = sqlite3_mprintf("%s/%s", p->zBase, zFile);
  pReq = sqlite3_bcv_job_request(pJob, (void*)"fixture-etag", fixtureFetchCb);
  if( zUri==0 || pReq==0 ){
    sqlite3_free(zUri);
    sqlite3_bcv_job_error(pJob, SQLITE_NOMEM, "fixture request allocation failed");
    return;
  }
  sqlite3_bcv_request_set_uri(pReq, zUri);
  sqlite3_bcv_request_set_log(pReq, zFile);
  sqlite3_free(zUri);
}

static void fixtureUnsupported(sqlite3_bcv_container *p, sqlite3_bcv_job *j){
  (void)p;
  sqlite3_bcv_job_error(j, SQLITE_READONLY, "fixture storage is read-only");
}

static sqlite3_bcv_module fixtureModule = {
  fixtureOpen,
  fixtureClose,
  fixtureFetch,
  0,
  0,
  0,
  fixtureUnsupported,
  fixtureUnsupported
};

int cloudsqliteTestInit(void){
  return sqlite3_bcv_create_module("fixture", &fixtureModule, 0);
}
