from unittest.mock import Mock

from botocore.exceptions import ClientError
import pytest
from s3_helper import list_prefix


@pytest.mark.parametrize('first_page',
                         [None, {}, {
                             'Contents': [{
                                 'Key': 'item'
                             }]
                         }])
def test_list_denial_after_a_successful_page_is_an_error(first_page):

    def pages():
        if first_page is not None:
            yield first_page
        raise ClientError({'Error': {'Code': 'AccessDenied'}}, 'ListObjectsV2')

    client = Mock()
    client.get_paginator.return_value.paginate.return_value = pages()
    if first_page is None:
        assert list_prefix(client, 'bucket', 'private/other/', None) is False
    else:
        with pytest.raises(ClientError):
            list_prefix(client, 'bucket', 'private/other/', None)
