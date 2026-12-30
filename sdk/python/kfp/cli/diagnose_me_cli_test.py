import enum
import json
from unittest import mock

from kfp.cli import diagnose_me_cli
from kfp.cli.diagnose_me import utility


class _FakeCheck(enum.Enum):
    CHECK_OK = 1
    CHECK_ERR = 2


def test_print_to_sdtout_handles_failed_checks():
    ok_res = utility.ExecutorResponse(stdout='healthy', stderr='', return_code=0)
    err_res = utility.ExecutorResponse(stdout='', stderr='secret err', return_code=1)

    with mock.patch('click.echo') as mock_echo:
        # 1. Mixed results 
        diagnose_me_cli.print_to_sdtout(
            {_FakeCheck.CHECK_OK: ok_res, _FakeCheck.CHECK_ERR: err_res},
            human_readable=True,
        )
        printed = mock_echo.call_args[0][0]
        assert 'CHECK_OK' in printed
        assert 'CHECK_ERR failed' in printed
        assert 'secret err' not in printed

        # 2. All checks failed
        diagnose_me_cli.print_to_sdtout(
            {_FakeCheck.CHECK_ERR: err_res},
            human_readable=True,
        )
        assert mock_echo.call_args[0][0] == 'CHECK_ERR failed'

        # 3. JSON output mode (stderr included)
        diagnose_me_cli.print_to_sdtout(
            {_FakeCheck.CHECK_ERR: err_res},
            human_readable=False,
        )
        parsed = json.loads(mock_echo.call_args[0][0])
        assert 'secret err' in parsed['CHECK_ERR']
