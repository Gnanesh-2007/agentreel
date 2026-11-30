import pytest

from shop.pricing import apply_discount


def test_ten_percent_off():
    assert apply_discount(200, 10) == 180


def test_fractional_price():
    assert round(apply_discount(19.99, 15), 2) == 16.99


def test_zero_percent_is_unchanged():
    assert apply_discount(50, 0) == 50


def test_rejects_percent_over_100():
    with pytest.raises(ValueError):
        apply_discount(50, 150)
