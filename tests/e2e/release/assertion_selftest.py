"""Negative controls for release assertion code, never against real services."""
import contextlib
import io
import json
from pathlib import Path
import tempfile
import unittest
from unittest import mock
import security_audit as audit
import proxy

class Assertions(unittest.TestCase):
    def fixture(self, *, bad_request=None, bad_handshake=None, no_ops=False):
        def req(method,path,obj=None,headers=None,use_session=True):
            if path=='/auth/me':return 200,{},b'{}'
            if path=='/config-import/preview':return (bad_request if bad_request is not None else 200),{},b'{}'
            if path=='/nodes' and method=='GET':return 401,{},b'{}'
            if path=='/settings' and method=='PATCH':return 403,{},b'{}'
            raise AssertionError((method,path))
        calls=iter([101,401,403,403] if bad_handshake is None else bad_handshake)
        return contextlib.ExitStack(),req,calls

    def run_matrix(self, *, mutate=None, handshakes=None, no_ops=False):
        stack,req,calls=self.fixture(bad_handshake=handshakes)
        if mutate:
            original=req
            def req(method,path,obj=None,headers=None,use_session=True):
                value=original(method,path,obj,headers,use_session)
                return mutate(method,path,headers or {},use_session,value)
        with stack:
            stack.enter_context(mock.patch.object(audit,'login',return_value={'Set-Cookie':'HttpOnly; SameSite=Strict'}))
            stack.enter_context(mock.patch.object(audit,'identity',return_value={'node_id':'fixture','secret':'fixture'}))
            stack.enter_context(mock.patch.object(audit,'cookie',return_value='fixture'))
            stack.enter_context(mock.patch.object(audit,'operations',return_value=[] if no_ops else [('GET','/nodes','n','admin'),('PATCH','/settings','s','admin')]))
            stack.enter_context(mock.patch.object(audit,'request',side_effect=req))
            stack.enter_context(mock.patch.object(audit,'handshake',side_effect=lambda *_:next(calls)))
            stack.enter_context(contextlib.redirect_stdout(io.StringIO()))
            stack.enter_context(contextlib.redirect_stderr(io.StringIO()))
            audit.matrix()

    def test_expected_results_pass(self):
        self.run_matrix()
        proxy.require_nginx_limit_log('', 'limiting requests, by zone "zfrp_agent_bootstrap"')
        audit.require_unchanged_config({'x':1},{'x':1},True)

    def test_preview_and_each_websocket_reject_wrong_status(self):
        with self.assertRaises(RuntimeError):
            self.run_matrix(mutate=lambda m,p,h,u,v:(500,{},b'') if p=='/config-import/preview' else v)
        for statuses in ([401,401,403,403],[101,500,403,403],[101,401,500,403],[101,401,403,500]):
            with self.subTest(statuses=statuses),self.assertRaises(RuntimeError):self.run_matrix(handshakes=statuses)
        for statuses in ([101,101,403,403],[101,401,101,403],[101,401,403,101]):
            with self.subTest(statuses=statuses),self.assertRaises(SystemExit) as cm:self.run_matrix(handshakes=statuses)
            self.assertEqual(cm.exception.code,42)

    def test_administrative_and_cross_site_nonexpected_status_fails(self):
        for desired in (400,404,422,500,302):
            with self.subTest(status=desired),self.assertRaises(RuntimeError):
                self.run_matrix(mutate=lambda m,p,h,u,v:(desired,{},b'') if p=='/nodes' else v)
        for mode in ('device','anonymous'):
            with self.subTest(mode=mode),self.assertRaises(RuntimeError):
                self.run_matrix(mutate=lambda m,p,h,u,v:(500,{},b'') if p=='/nodes' and (('Authorization' in h)==(mode=='device')) else v)
        for header,value in (('Origin','https://outside.invalid'),('Sec-Fetch-Site','cross-site'),('Sec-Fetch-Site','same-site')):
            with self.subTest(header=header,value=value),self.assertRaises(RuntimeError):
                self.run_matrix(mutate=lambda m,p,h,u,v:(500,{},b'') if p=='/settings' and h.get(header)==value else v)
        with self.assertRaises(RuntimeError):self.run_matrix(no_ops=True)

    def test_revoked_and_expired_unexpected_status_fails(self):
        with mock.patch.object(audit,'identity',return_value={'node_id':'fixture','secret':'fixture'}), mock.patch.object(audit,'handshake',return_value=401), mock.patch.object(audit,'operations',return_value=[('GET','/nodes','n','admin')]), mock.patch.object(audit,'request',return_value=(500,{},b'')), contextlib.redirect_stdout(io.StringIO()):
            with self.assertRaises(RuntimeError):audit.revoked()
        def req(method,path,*args):return (204,{},b'') if path=='/auth/logout' else (500,{},b'')
        with mock.patch.object(audit,'login'), mock.patch.object(audit,'cookie',return_value='fixture'), mock.patch.object(audit,'operations',return_value=[('GET','/nodes','n','admin')]), mock.patch.object(audit,'request',side_effect=req), contextlib.redirect_stdout(io.StringIO()):
            with self.assertRaises(RuntimeError):audit.expired_session()

    def test_scanner_source_failure_fails(self):
        with tempfile.TemporaryDirectory(dir=audit.root) as tmp:
            base=Path(tmp); instance=base/'instances'/'fixture'/'current';instance.mkdir(parents=True)
            (instance/'token').write_text('fixture-token-value-long')
            (base/'expiry-private.json').write_text(json.dumps({'code':'fixture-code-value-long'}))
            def req(method,path,*args):
                if path.startswith('/frpc?'):return 200,{},json.dumps({'items':[{'node_id':'fixture','id':'fixture'}]}).encode()
                return 500,{},b''
            with mock.patch.object(audit,'root',base), mock.patch.object(audit,'use_saved_session'), mock.patch.object(audit,'identity',return_value={'node_id':'fixture','secret':'fixture-secret-value-long'}), mock.patch.object(audit.flow,'cmd',return_value=str(base)), mock.patch.object(audit,'request',side_effect=req):
                with self.assertRaises(RuntimeError):audit.secrets_regression()

    def test_config_preview_scan_failure_fails(self):
        with tempfile.TemporaryDirectory(dir=audit.root) as tmp:
            base=Path(tmp); instance=base/'instances'/'fixture'/'current';instance.mkdir(parents=True)
            (instance/'token').write_text('fixture-token-value-long')
            (base/'expiry-private.json').write_text(json.dumps({'code':'fixture-code-value-long'}))
            def req(method,path,*args):
                if path.startswith('/frpc?'):return 200,{},json.dumps({'items':[{'node_id':'fixture','id':'fixture'}]}).encode()
                if path=='/config-import/preview':return 500,{},b''
                return 200,{},b'{}'
            fake=mock.Mock(returncode=0,stdout=b'',stderr=b'')
            with mock.patch.object(audit,'root',base), mock.patch.object(audit,'use_saved_session'), mock.patch.object(audit,'identity',return_value={'node_id':'fixture','secret':'fixture-secret-value-long'}), mock.patch.object(audit.flow,'cmd',return_value=str(base)), mock.patch.object(audit,'request',side_effect=req), mock.patch.object(audit.subprocess,'run',return_value=fake):
                with self.assertRaises(RuntimeError):audit.secrets_regression()

    def test_unclassified_openapi_operation_fails(self):
        with tempfile.TemporaryDirectory(dir=audit.root) as tmp:
            base=Path(tmp);api=base/'source'/'api';api.mkdir(parents=True)
            (api/'openapi.yaml').write_text('paths:\n  /fixture:\n    get:\n      operationId: missingAccess\n')
            with mock.patch.object(audit,'root',base),self.assertRaises(RuntimeError):audit.operations()

    def test_config_difference_and_missing_nginx_evidence_fail(self):
        with self.assertRaises(RuntimeError):audit.require_unchanged_config({'x':1},{'x':2},True)
        audit.require_unchanged_config({'x':1},{'x':2},False)
        for stdout,stderr in (('', ''),('limiting requests','other zone'),('','zfrp_agent_bootstrap')):
            with self.subTest(stdout=stdout,stderr=stderr),self.assertRaises(RuntimeError):proxy.require_nginx_limit_log(stdout,stderr)

if __name__=='__main__':unittest.main(verbosity=2)
