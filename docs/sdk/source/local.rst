kfp.local
==========================

.. note::

   This module runs components and pipelines from your own Python program,
   as subprocesses or Docker containers on your machine, without an API
   server. To run the Kubeflow Pipelines server and UI on your machine
   instead, with run history, caching and the regular SDK client, see
   :doc:`/user-guides/run-locally` (``pip install "kfp[local]"``, then
   ``kfp local ui``).

.. automodule:: kfp.local

Inspecting the local task cache
------------------------------

``LocalCache.list_keys`` lists current-format cache records, and ``get``
returns their cached outputs. ``delete`` invalidates a selected record without
removing output artifacts or other records. Invalid or stale records remain
listed so they can be explicitly removed; ``get`` treats them as cache misses.
Legacy record formats are not included, and no automatic pruning is performed.

.. code-block:: python

   from kfp.local.cache import LocalCache

   cache = LocalCache(cache_root="/path/to/local-cache")
   for key in cache.list_keys():
       print(key, cache.get(key))
   cache.delete("key-to-invalidate")

.. autoclass:: kfp.local.cache.LocalCache
   :members: compute_key, get, put, list_keys, delete
