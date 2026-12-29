# SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
#
# SPDX-License-Identifier: Apache-2.0

"""Unit tests for the log-level commands of tools/drx.py across regions.

A backend's Alexa and SmartThings skill Lambdas also run outside its region, yet read their log level from the backend's region. Run with `pytest test/unittest/`; no AWS credentials and no deployed stack needed.
"""
import os
import sys
from types import SimpleNamespace
from unittest.mock import MagicMock

import pytest

sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), "../../tools"))

import drx  # noqa: E402

SKILL = 'rmng-alexa-skill-us-east-1'
OTHER_BACKEND_SKILL = 'rmng-alexa-skill-ap-south-1'


class FakeLambda:
    """One region's Lambda service: function name -> environment variables."""

    def __init__(self, region, functions):
        self.meta = SimpleNamespace(region_name=region)
        self.functions = functions

    def get_paginator(self, _operation):
        functions = [{'FunctionName': name, 'Environment': {'Variables': env}} for name, env in self.functions.items()]
        return SimpleNamespace(paginate=lambda: [{'Functions': functions}])

    def get_function_configuration(self, FunctionName):
        return {'Environment': {'Variables': dict(self.functions[FunctionName])}}

    def update_function_configuration(self, FunctionName, Environment):
        self.functions[FunctionName] = Environment['Variables']

    def rlog(self, function_name):
        return self.functions[function_name].get('RLOG')


@pytest.fixture
def deployment(monkeypatch):
    """A backend in us-east-1 whose skill Lambda also runs in eu-west-1, next to the skill Lambda of a backend in ap-south-1."""
    lambdas = {
        'us-east-1': FakeLambda('us-east-1', {
            'rmng-user-get': {},
            SKILL: {'RMNG_REGION': 'us-east-1'},
        }),
        'eu-west-1': FakeLambda('eu-west-1', {
            SKILL: {'RMNG_REGION': 'us-east-1'},
            OTHER_BACKEND_SKILL: {'RMNG_REGION': 'ap-south-1'},
            'not-an-rmng-function': {},
        }),
    }
    ssm = {region: MagicMock() for region in lambdas}
    clients = {'lambda': lambdas, 'ssm': ssm}
    monkeypatch.setattr(drx.boto3, 'client', lambda service, region_name=None: clients[service][region_name])
    monkeypatch.setattr(drx, 'regional_stack_regions', lambda: set(lambdas))
    monkeypatch.setenv('AWS_REGION', 'us-east-1')
    return SimpleNamespace(lambdas=lambdas, ssm=ssm)


def test_set_log_for_all_reaches_the_backends_lambdas_in_every_region(deployment):
    drx.DrX().set_log_config_all('debug')

    backend, skill_region = deployment.lambdas['us-east-1'], deployment.lambdas['eu-west-1']
    assert backend.rlog('rmng-user-get') == '{"level": "debug"}'
    assert backend.rlog(SKILL) == '{"level": "debug"}'
    assert skill_region.rlog(SKILL) == '{"level": "debug"}'
    assert skill_region.rlog(OTHER_BACKEND_SKILL) is None
    assert skill_region.rlog('not-an-rmng-function') is None
    deployment.ssm['us-east-1'].put_parameter.assert_called_once()
    assert deployment.ssm['us-east-1'].put_parameter.call_args.kwargs['Name'] == '/rmng/rlog/global'
    deployment.ssm['eu-west-1'].put_parameter.assert_not_called()


def test_set_log_for_one_function_reaches_every_regional_copy(deployment):
    drx.DrX().set_log_config(SKILL, 'trace')

    for region in ('us-east-1', 'eu-west-1'):
        assert deployment.lambdas[region].functions[SKILL] == {'RMNG_REGION': 'us-east-1', 'RLOG': '{"level": "trace"}'}
    assert deployment.lambdas['us-east-1'].rlog('rmng-user-get') is None
    assert deployment.ssm['us-east-1'].put_parameter.call_args.kwargs['Name'] == f'/rmng/rlog/{SKILL}'
    deployment.ssm['eu-west-1'].put_parameter.assert_not_called()


def test_reset_clears_every_regional_copy(deployment):
    tool = drx.DrX()
    tool.set_log_config(SKILL, 'trace')

    tool.set_log_config(SKILL, reset=True)

    for region in ('us-east-1', 'eu-west-1'):
        assert deployment.lambdas[region].rlog(SKILL) == ''
    assert deployment.ssm['us-east-1'].delete_parameter.call_args.kwargs['Name'] == f'/rmng/rlog/{SKILL}'


def test_regional_stack_regions_reads_the_stackfile():
    assert {'eu-west-1', 'us-west-2', 'ap-northeast-1'} <= drx.regional_stack_regions()
